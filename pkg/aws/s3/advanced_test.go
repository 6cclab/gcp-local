package s3

import (
	"bytes"
	"compress/gzip"
	"strings"
	"testing"
	"time"
)

func TestTierFor(t *testing.T) {
	archive := tieringRule{ArchiveDays: 90, DeepArchiveDays: 180}
	for _, c := range []struct {
		days int
		rule tieringRule
		want string
	}{
		{0, tieringRule{}, tierFrequent},
		{29, tieringRule{}, tierFrequent},
		{30, tieringRule{}, tierInfrequent},
		{89, tieringRule{}, tierInfrequent},
		{90, tieringRule{}, tierArchiveInstant},
		{1000, tieringRule{}, tierArchiveInstant}, // archive tiers are opt-in
		{89, archive, tierInfrequent},
		{90, archive, tierArchive},
		{179, archive, tierArchive},
		{180, archive, tierDeepArchive},
		{200, tieringRule{ArchiveDays: 120}, tierArchive},
		{100, tieringRule{ArchiveDays: 120}, tierArchiveInstant},
	} {
		if got := tierFor(time.Duration(c.days)*day, c.rule); got != c.want {
			t.Errorf("tierFor(%d days, %+v) = %s, want %s", c.days, c.rule, got, c.want)
		}
	}
}

func TestArchiveState(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	written := now.Add(-100 * day)
	rule := tieringRule{ArchiveDays: 90}

	st := archiveStateOf(now, archiveInput{Class: classIntelligent, Modified: written, Rule: rule})
	if !st.Archived || st.ArchiveStatus != tierArchive {
		t.Errorf("idle object = %+v, want archived", st)
	}
	st = archiveStateOf(now, archiveInput{Class: classIntelligent, Modified: written, Accessed: now.Add(-day), Rule: rule})
	if st.Archived {
		t.Errorf("object read yesterday = %+v, want readable", st)
	}
	ready := now.Add(time.Hour)
	st = archiveStateOf(now, archiveInput{Class: classIntelligent, Modified: written, Ready: ready, Rule: rule})
	if !st.Archived || st.Restore != `ongoing-request="true"` {
		t.Errorf("restoring object = %+v", st)
	}
	st = archiveStateOf(ready, archiveInput{Class: classIntelligent, Modified: written, Ready: ready, Rule: rule})
	if st.Archived || st.Tier != tierFrequent {
		t.Errorf("restored object = %+v, want Frequent Access", st)
	}

	glacier := archiveInput{Class: "GLACIER", Modified: written}
	if !archiveStateOf(now, glacier).Archived {
		t.Error("a GLACIER object should be archived")
	}
	glacier.Ready, glacier.Expiry = now.Add(-time.Hour), now.Add(day)
	st = archiveStateOf(now, glacier)
	if st.Archived || !strings.Contains(st.Restore, `ongoing-request="false", expiry-date="`) {
		t.Errorf("restored GLACIER object = %+v", st)
	}
	if st = archiveStateOf(now.Add(2*day), glacier); !st.Archived || st.Restore != "" {
		t.Errorf("GLACIER object after its restore expired = %+v", st)
	}
	if archiveStateOf(now, archiveInput{Class: "STANDARD", Modified: written}).Archived {
		t.Error("a STANDARD object is never archived")
	}
}

func TestRestoreDelay(t *testing.T) {
	for _, c := range []struct {
		class, tier, requested string
		want                   time.Duration
	}{
		{"GLACIER", "", "Expedited", 5 * time.Minute},
		{"GLACIER", "", "Standard", 5 * time.Hour},
		{"GLACIER", "", "", 5 * time.Hour},
		{"GLACIER", "", "Bulk", 12 * time.Hour},
		{"DEEP_ARCHIVE", "", "Standard", 12 * time.Hour},
		{"DEEP_ARCHIVE", "", "Bulk", 48 * time.Hour},
		{classIntelligent, tierArchive, "", 12 * time.Hour},
		{classIntelligent, tierDeepArchive, "", 48 * time.Hour},
	} {
		if got := restoreDelay(c.class, c.tier, c.requested); got != c.want {
			t.Errorf("restoreDelay(%s, %s, %s) = %v, want %v", c.class, c.tier, c.requested, got, c.want)
		}
	}
}

func TestTieringConfigValidate(t *testing.T) {
	good := tieringConfig{Status: "Enabled", Tierings: []struct {
		Days       int    `xml:"Days"`
		AccessTier string `xml:"AccessTier"`
	}{{90, tierArchive}, {180, tierDeepArchive}}}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	if r := good.rule(); r.ArchiveDays != 90 || r.DeepArchiveDays != 180 {
		t.Errorf("rule = %+v", r)
	}
	for name, days := range map[string]int{tierArchive: 89, tierDeepArchive: 179} {
		bad := tieringConfig{Status: "Enabled", Tierings: []struct {
			Days       int    `xml:"Days"`
			AccessTier string `xml:"AccessTier"`
		}{{days, name}}}
		if bad.validate() == nil {
			t.Errorf("%s at %d days should be refused", name, days)
		}
	}
	if (&tieringConfig{Status: "On"}).validate() == nil {
		t.Error("an unknown status should be refused")
	}
}

func TestParseDirectoryBucketName(t *testing.T) {
	for name, want := range map[string]struct {
		base, zone string
		ok         bool
	}{
		"photos--use1-az4--x-s3":                     {"photos", "use1-az4", true},
		"my-data-1--usw2-az1--x-s3":                  {"my-data-1", "usw2-az1", true},
		"edge--usw2-lax1-az1--x-s3":                  {"edge", "usw2-lax1-az1", true},
		"photos":                                     {},
		"photos--x-s3":                               {},
		"photos--use1-az4--x-s2":                     {},
		"ab--use1-az4--x-s3":                         {}, // base name under 3 characters
		"Photos--use1-az4--x-s3":                     {},
		"-photos--use1-az4--x-s3":                    {},
		"pho--tos--use1-az4--x-s3":                   {},
		strings.Repeat("a", 60) + "--use1-az4--x-s3": {},
	} {
		base, zone, ok := parseDirectoryBucketName(name)
		if base != want.base || zone != want.zone || ok != want.ok {
			t.Errorf("parseDirectoryBucketName(%q) = %q, %q, %v", name, base, zone, ok)
		}
	}
	if got := directoryHost("photos--use1-az4--x-s3.s3express-use1-az4.us-east-1.amazonaws.com"); got != "photos--use1-az4--x-s3" {
		t.Errorf("zonal host names bucket %q", got)
	}
	if got := directoryHost("photos--use1-az4--x-s3.127.0.0.1"); got != "photos--use1-az4--x-s3" {
		t.Errorf("local zonal host names bucket %q", got)
	}
	if got := directoryHost("photos.s3.amazonaws.com"); got != "" {
		t.Errorf("general purpose host names bucket %q", got)
	}
}

func TestDirectoryRules(t *testing.T) {
	if checkDirectoryBucket("photos--use1-az4--x-s3", "use1-az4", "AvailabilityZone", "SingleAvailabilityZone") != nil {
		t.Error("a valid directory bucket was refused")
	}
	if checkDirectoryBucket("photos--use1-az4--x-s3", "use1-az5", "", "") == nil {
		t.Error("a location that doesn't match the name should be refused")
	}
	if checkDirectoryBucket("photos", "", "", "") == nil {
		t.Error("a general purpose name should be refused for a directory bucket")
	}
	if validBucketName("photos--use1-az4--x-s3") {
		t.Error("a general purpose bucket can't use a directory bucket name")
	}
	for _, op := range []string{"ListObjects", "PutBucketVersioning", "PutObjectTagging", "PutObjectAcl", "ListObjectVersions"} {
		if !directoryUnsupported(op) {
			t.Errorf("%s should be refused for a directory bucket", op)
		}
	}
	for _, op := range []string{"PutObject", "GetObject", "ListObjectsV2", "CopyObject", "CreateMultipartUpload", "DeleteObjects"} {
		if directoryUnsupported(op) {
			t.Errorf("%s should work in a directory bucket", op)
		}
	}
	for _, c := range []struct {
		prefix, delimiter string
		ok                bool
	}{
		{"", "", true}, {"", "/", true}, {"a/b/", "/", true}, {"a/b", "/", false}, {"a/", "-", false}, {"a/", "", true},
	} {
		if err := checkDirectoryList(c.prefix, c.delimiter); (err == nil) != c.ok {
			t.Errorf("checkDirectoryList(%q, %q) = %v", c.prefix, c.delimiter, err)
		}
	}
	if checkDirectoryCopy("aaa--use1-az4--x-s3", "bbb--use1-az4--x-s3") != nil || checkDirectoryCopy("a", "b") != nil {
		t.Error("copies between buckets of one type should work")
	}
	if checkDirectoryCopy("a", "bbb--use1-az4--x-s3") == nil || checkDirectoryCopy("bbb--use1-az4--x-s3", "a") == nil {
		t.Error("copies between bucket types should be refused")
	}
	for op, want := range map[string]string{"GetObject": "CreateSession", "ListObjectsV2": "CreateSession", "CreateBucket": "CreateDirectoryBucket",
		"DeleteBucket": "DeleteDirectoryBucket", "PutBucketPolicy": "PutDirectoryBucketPolicy", "GetBucketPolicy": "GetDirectoryBucketPolicy"} {
		if got := directoryOperation(op); got != want {
			t.Errorf("directoryOperation(%s) = %s, want %s", op, got, want)
		}
	}
}

func TestMRAPRouting(t *testing.T) {
	regions := []mrapRegion{{Bucket: "east", Region: "us-east-1", Dial: 100}, {Bucket: "west", Region: "us-west-2", Dial: 100}}
	if r, ok := pickMRAPRoute(regions); !ok || r.Bucket != "east" {
		t.Errorf("route = %+v, %v; want east", r, ok)
	}
	dialed, err := applyMRAPRoutes(regions, []mrapRouteXML{{Region: "us-east-1", Dial: 0}})
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := pickMRAPRoute(dialed); !ok || r.Bucket != "west" {
		t.Errorf("route with east at 0 = %+v, %v; want west", r, ok)
	}
	if regions[0].Dial != 100 {
		t.Error("applyMRAPRoutes changed its input")
	}
	dialed, _ = applyMRAPRoutes(dialed, []mrapRouteXML{{Region: "us-west-2", Dial: 0}})
	if _, ok := pickMRAPRoute(dialed); ok {
		t.Error("all dials at 0 should have no route")
	}
	if _, err := applyMRAPRoutes(regions, []mrapRouteXML{{Region: "eu-west-1", Dial: 100}}); err == nil {
		t.Error("a route for a Region without a bucket should be refused")
	}
	if _, err := applyMRAPRoutes(regions, []mrapRouteXML{{Region: "us-east-1", Dial: 101}}); err == nil {
		t.Error("a dial above 100 should be refused")
	}
	for host, want := range map[string]string{
		"abc123.mrap.accesspoint.s3-global.amazonaws.com": "abc123.mrap",
		"abc123.mrap.accesspoint.s3-global.localhost":     "abc123.mrap",
		"bucket.s3.amazonaws.com":                         "",
	} {
		if got := mrapHost(host); got != want {
			t.Errorf("mrapHost(%q) = %q, want %q", host, got, want)
		}
	}
	for ref, want := range map[string]string{
		"arn:aws:s3::000000000000:accesspoint/abc123.mrap": "abc123.mrap",
		"abc123.mrap": "abc123.mrap",
		"arn:aws:s3:us-east-1:000000000000:accesspoint/ap": "",
		"arn:aws:s3::000000000000:accesspoint/plain":       "",
		"plain-bucket": "",
	} {
		if got, _ := mrapReference(ref); got != want {
			t.Errorf("mrapReference(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestParseManifestCSV(t *testing.T) {
	tasks, err := parseManifestCSV(strings.NewReader("data,photos/a%20b.jpg\ndata,c.txt,v1\n\n"), []string{"Bucket", "Key", "VersionId"})
	if err == nil {
		t.Fatalf("a row with too few columns should fail, got %v", tasks)
	}
	tasks, err = parseManifestCSV(strings.NewReader("data,photos/a%20b.jpg\ndata,c.txt\n\n"), []string{"Bucket", "Key"})
	if err != nil || len(tasks) != 2 || tasks[0].Key != "photos/a b.jpg" || tasks[1].Key != "c.txt" {
		t.Fatalf("tasks = %+v, %v", tasks, err)
	}
	tasks, err = parseManifestCSV(strings.NewReader("data,c.txt,v1\n"), []string{"Bucket", "Key", "VersionId"})
	if err != nil || tasks[0].VersionID != "v1" {
		t.Fatalf("versioned tasks = %+v, %v", tasks, err)
	}
	if _, err := parseManifestCSV(strings.NewReader("a\n"), []string{"Key"}); err == nil {
		t.Error("a manifest without a Bucket column should fail")
	}
	if _, err := parseManifestCSV(strings.NewReader(",key\n"), []string{"Bucket", "Key"}); err == nil {
		t.Error("an empty bucket should fail")
	}
}

func TestParseInventory(t *testing.T) {
	m, err := parseInventoryManifest([]byte(`{"fileFormat":"CSV","fileSchema":"Bucket, Key, VersionId, IsLatest","files":[{"key":"data/1.csv.gz"}],"destinationBucket":"arn:aws:s3:::reports"}`))
	if err != nil || len(m.Files) != 1 || m.DestinationBucket != "arn:aws:s3:::reports" {
		t.Fatalf("manifest = %+v, %v", m, err)
	}
	if _, err := parseInventoryManifest([]byte(`{"fileFormat":"ORC"}`)); err == nil {
		t.Error("an ORC inventory should be refused")
	}
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	zw.Write([]byte(`"src","dir%2Ffile.txt","v1","true"` + "\n"))
	zw.Close()
	tasks, err := readInventoryFile(zipped.Bytes(), m.FileSchema)
	if err != nil || len(tasks) != 1 || tasks[0].Key != "dir/file.txt" || tasks[0].VersionID != "v1" || tasks[0].Bucket != "src" {
		t.Fatalf("inventory tasks = %+v, %v", tasks, err)
	}
	plain, err := readInventoryFile([]byte(`"src","a.txt","","true"`+"\n"), m.FileSchema)
	if err != nil || len(plain) != 1 {
		t.Fatalf("plain inventory = %+v, %v", plain, err)
	}
}

func TestJobRules(t *testing.T) {
	for _, c := range []struct {
		from         string
		confirmation bool
		want         string
	}{
		{"New", false, "Preparing"}, {"Preparing", false, "Ready"}, {"Preparing", true, "Suspended"},
		{"Ready", false, "Active"}, {"Suspended", true, "Suspended"}, {"Complete", false, "Complete"},
	} {
		if got := nextJobStatus(c.from, c.confirmation); got != c.want {
			t.Errorf("nextJobStatus(%s, %v) = %s, want %s", c.from, c.confirmation, got, c.want)
		}
	}
	for _, c := range []struct {
		run, failed int
		want        bool
	}{{999, 999, false}, {1000, 500, false}, {1000, 501, true}, {5000, 100, false}} {
		if got := jobExceedsFailureRate(c.run, c.failed); got != c.want {
			t.Errorf("jobExceedsFailureRate(%d, %d) = %v", c.run, c.failed, got)
		}
	}
	results := []taskResult{
		{batchTask: batchTask{"data", "a b.txt", ""}, Succeeded: true, HTTP: 200, Message: "ok"},
		{batchTask: batchTask{"data", "dir/c.txt", "v1"}, HTTP: 404, Code: "NoSuchKey", Message: "missing"},
	}
	all := string(reportCSV(results, ""))
	if all != "data,a%20b.txt,,succeeded,,200,ok\ndata,dir/c.txt,v1,failed,NoSuchKey,404,missing\n" {
		t.Errorf("report = %q", all)
	}
	if failed := string(reportCSV(results, "FailedTasksOnly")); strings.Contains(failed, "succeeded") || !strings.Contains(failed, "failed") {
		t.Errorf("failed-only report = %q", failed)
	}
}

func TestObjectLambdaTransformation(t *testing.T) {
	cfg, err := olapRecord{Configuration: `<SupportingAccessPoint>arn:aws:s3:us-east-1:000000000000:accesspoint/ap</SupportingAccessPoint>` +
		`<TransformationConfigurations><TransformationConfiguration><Actions><Action>GetObject</Action></Actions>` +
		`<ContentTransformation><AwsLambda><FunctionArn>arn:aws:lambda:us-east-1:000000000000:function:up</FunctionArn><FunctionPayload>x</FunctionPayload></AwsLambda></ContentTransformation>` +
		`</TransformationConfiguration></TransformationConfigurations>`}.config()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	if fn, payload, ok := cfg.transformation("GetObject"); !ok || !strings.HasSuffix(fn, ":function:up") || payload != "x" {
		t.Errorf("GetObject transformation = %q, %q, %v", fn, payload, ok)
	}
	if _, _, ok := cfg.transformation("HeadObject"); ok {
		t.Error("HeadObject has no transformation")
	}
	if got := objectLambdaHost("up-000000000000.s3-object-lambda.eu-west-1.amazonaws.com"); got != "arn:aws:s3-object-lambda:eu-west-1:000000000000:accesspoint/up" {
		t.Errorf("host ARN = %q", got)
	}
	if got := objectLambdaHost("up-000000000000.s3-object-lambda.localhost"); got != "arn:aws:s3-object-lambda::000000000000:accesspoint/up" {
		t.Errorf("local host ARN = %q", got)
	}
}

package s3tables_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3tables"
	"github.com/aws/aws-sdk-go-v2/service/s3tables/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	tables "github.com/6cclab/stackyard/pkg/aws/s3tables"
)

func code(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

func TestTableBucketsNamespacesAndTables(t *testing.T) {
	ctx := t.Context()
	st := awstest.New(t)
	clock := awstest.NewClock()
	objects, err := s3.Open(st.StateDir, awslocal.NewTargets(), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { objects.Close() })
	st.Edge.Handle("s3", objects.Handler())
	svc := tables.Open(st.StateDir, clock.Now, objects)
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("s3tables", svc.Handler())
	c := s3tables.NewFromConfig(st.Config())

	if _, err := c.CreateTableBucket(ctx, &s3tables.CreateTableBucketInput{Name: aws.String("Bad_Name")}); code(err) != "BadRequestException" {
		t.Errorf("create with an invalid name = %v", err)
	}
	bucket, err := c.CreateTableBucket(ctx, &s3tables.CreateTableBucketInput{Name: aws.String("analytics"), Tags: map[string]string{"team": "data"}})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(bucket.Arn) != "arn:aws:s3tables:us-east-1:000000000000:bucket/analytics" {
		t.Errorf("table bucket ARN = %s", aws.ToString(bucket.Arn))
	}
	if _, err := c.CreateTableBucket(ctx, &s3tables.CreateTableBucketInput{Name: aws.String("analytics")}); code(err) != "ConflictException" {
		t.Errorf("second create = %v", err)
	}
	got, err := c.GetTableBucket(ctx, &s3tables.GetTableBucketInput{TableBucketARN: bucket.Arn})
	if err != nil || aws.ToString(got.Name) != "analytics" || aws.ToString(got.OwnerAccountId) != "000000000000" || got.CreatedAt == nil {
		t.Fatalf("table bucket = %+v, %v", got, err)
	}
	if _, err := c.GetTableBucket(ctx, &s3tables.GetTableBucketInput{TableBucketARN: aws.String("arn:aws:s3tables:us-east-1:000000000000:bucket/missing")}); code(err) != "NotFoundException" {
		t.Errorf("get of a missing bucket = %v", err)
	}
	if _, err := c.CreateTableBucket(ctx, &s3tables.CreateTableBucketInput{Name: aws.String("archive")}); err != nil {
		t.Fatal(err)
	}
	list, err := c.ListTableBuckets(ctx, &s3tables.ListTableBucketsInput{Prefix: aws.String("an")})
	if err != nil || len(list.TableBuckets) != 1 || aws.ToString(list.TableBuckets[0].Name) != "analytics" {
		t.Fatalf("buckets with prefix = %+v, %v", list, err)
	}
	first, err := c.ListTableBuckets(ctx, &s3tables.ListTableBucketsInput{MaxBuckets: aws.Int32(1)})
	if err != nil || len(first.TableBuckets) != 1 || first.ContinuationToken == nil {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	second, err := c.ListTableBuckets(ctx, &s3tables.ListTableBucketsInput{MaxBuckets: aws.Int32(1), ContinuationToken: first.ContinuationToken})
	if err != nil || len(second.TableBuckets) != 1 || aws.ToString(second.TableBuckets[0].Name) != "archive" {
		t.Fatalf("second page = %+v, %v", second, err)
	}

	enc, err := c.GetTableBucketEncryption(ctx, &s3tables.GetTableBucketEncryptionInput{TableBucketARN: bucket.Arn})
	if err != nil || enc.EncryptionConfiguration.SseAlgorithm != types.SSEAlgorithmAes256 {
		t.Errorf("default encryption = %+v, %v", enc, err)
	}
	maintenance, err := c.GetTableBucketMaintenanceConfiguration(ctx, &s3tables.GetTableBucketMaintenanceConfigurationInput{TableBucketARN: bucket.Arn})
	if err != nil || maintenance.Configuration[string(types.TableBucketMaintenanceTypeIcebergUnreferencedFileRemoval)].Status != types.MaintenanceStatusEnabled {
		t.Errorf("default bucket maintenance = %+v, %v", maintenance, err)
	}
	if _, err := c.PutTableBucketMaintenanceConfiguration(ctx, &s3tables.PutTableBucketMaintenanceConfigurationInput{TableBucketARN: bucket.Arn,
		Type: types.TableBucketMaintenanceTypeIcebergUnreferencedFileRemoval, Value: &types.TableBucketMaintenanceConfigurationValue{
			Status: types.MaintenanceStatusEnabled, Settings: &types.TableBucketMaintenanceSettingsMemberIcebergUnreferencedFileRemoval{
				Value: types.IcebergUnreferencedFileRemovalSettings{UnreferencedDays: aws.Int32(7), NonCurrentDays: aws.Int32(30)}}}}); err != nil {
		t.Fatal(err)
	}
	maintenance, err = c.GetTableBucketMaintenanceConfiguration(ctx, &s3tables.GetTableBucketMaintenanceConfigurationInput{TableBucketARN: bucket.Arn})
	if err != nil {
		t.Fatal(err)
	}
	removal, _ := maintenance.Configuration["icebergUnreferencedFileRemoval"].Settings.(*types.TableBucketMaintenanceSettingsMemberIcebergUnreferencedFileRemoval)
	if removal == nil || aws.ToInt32(removal.Value.UnreferencedDays) != 7 {
		t.Errorf("stored bucket maintenance = %+v", maintenance.Configuration)
	}

	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"s3tables:*","Resource":"*"}]}`
	if _, err := c.GetTableBucketPolicy(ctx, &s3tables.GetTableBucketPolicyInput{TableBucketARN: bucket.Arn}); code(err) != "NotFoundException" {
		t.Errorf("policy before it is set = %v", err)
	}
	if _, err := c.PutTableBucketPolicy(ctx, &s3tables.PutTableBucketPolicyInput{TableBucketARN: bucket.Arn, ResourcePolicy: aws.String(policy)}); err != nil {
		t.Fatal(err)
	}
	if stored, err := c.GetTableBucketPolicy(ctx, &s3tables.GetTableBucketPolicyInput{TableBucketARN: bucket.Arn}); err != nil || aws.ToString(stored.ResourcePolicy) != policy {
		t.Errorf("bucket policy = %+v, %v", stored, err)
	}

	if _, err := c.CreateNamespace(ctx, &s3tables.CreateNamespaceInput{TableBucketARN: bucket.Arn, Namespace: []string{"Sales"}}); code(err) != "BadRequestException" {
		t.Errorf("namespace with capitals = %v", err)
	}
	ns, err := c.CreateNamespace(ctx, &s3tables.CreateNamespaceInput{TableBucketARN: bucket.Arn, Namespace: []string{"sales"}})
	if err != nil || len(ns.Namespace) != 1 || ns.Namespace[0] != "sales" {
		t.Fatalf("namespace = %+v, %v", ns, err)
	}
	if _, err := c.CreateNamespace(ctx, &s3tables.CreateNamespaceInput{TableBucketARN: bucket.Arn, Namespace: []string{"sales"}}); code(err) != "ConflictException" {
		t.Errorf("second namespace = %v", err)
	}
	if got, err := c.GetNamespace(ctx, &s3tables.GetNamespaceInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales")}); err != nil || got.Namespace[0] != "sales" || aws.ToString(got.NamespaceId) == "" {
		t.Errorf("get namespace = %+v, %v", got, err)
	}
	namespaces, err := c.ListNamespaces(ctx, &s3tables.ListNamespacesInput{TableBucketARN: bucket.Arn})
	if err != nil || len(namespaces.Namespaces) != 1 {
		t.Fatalf("namespaces = %+v, %v", namespaces, err)
	}

	table, err := c.CreateTable(ctx, &s3tables.CreateTableInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders"), Format: types.OpenTableFormatIceberg,
		Metadata: &types.TableMetadataMemberIceberg{Value: types.IcebergMetadata{Schema: &types.IcebergSchema{Fields: []types.SchemaField{
			{Name: aws.String("id"), Type: aws.String("long"), Required: true}, {Name: aws.String("total"), Type: aws.String("double")}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(aws.ToString(table.TableARN), "arn:aws:s3tables:us-east-1:000000000000:bucket/analytics/table/") || aws.ToString(table.VersionToken) == "" {
		t.Errorf("table = %+v", table)
	}
	if _, err := c.CreateTable(ctx, &s3tables.CreateTableInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders"), Format: types.OpenTableFormatIceberg}); code(err) != "ConflictException" {
		t.Errorf("second table = %v", err)
	}
	if _, err := c.CreateTable(ctx, &s3tables.CreateTableInput{TableBucketARN: bucket.Arn, Namespace: aws.String("nowhere"), Name: aws.String("t"), Format: types.OpenTableFormatIceberg}); code(err) != "NotFoundException" {
		t.Errorf("table in a missing namespace = %v", err)
	}
	for _, by := range []*s3tables.GetTableInput{
		{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders")},
		{TableArn: table.TableARN},
	} {
		got, err := c.GetTable(ctx, by)
		if err != nil || aws.ToString(got.Name) != "orders" || aws.ToString(got.TableARN) != aws.ToString(table.TableARN) || got.Format != types.OpenTableFormatIceberg ||
			!strings.HasSuffix(aws.ToString(got.WarehouseLocation), "--table-s3") || !strings.HasPrefix(aws.ToString(got.MetadataLocation), aws.ToString(got.WarehouseLocation)+"/metadata/00000-") {
			t.Fatalf("get table = %+v, %v", got, err)
		}
	}
	listed, err := c.ListTables(ctx, &s3tables.ListTablesInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales")})
	if err != nil || len(listed.Tables) != 1 || aws.ToString(listed.Tables[0].Name) != "orders" {
		t.Fatalf("tables = %+v, %v", listed, err)
	}

	// The first metadata file is in the table's backing bucket, and a writer
	// that adds a newer one moves the table to it.
	location, err := c.GetTableMetadataLocation(ctx, &s3tables.GetTableMetadataLocationInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders")})
	if err != nil {
		t.Fatal(err)
	}
	backing := strings.TrimPrefix(aws.ToString(location.WarehouseLocation), "s3://")
	st3 := awss3.NewFromConfig(st.Config(), func(o *awss3.Options) { o.UsePathStyle = true })
	listing, err := st3.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String(backing)})
	if err != nil || len(listing.Contents) != 1 || !strings.HasPrefix(aws.ToString(listing.Contents[0].Key), "metadata/00000-") {
		t.Fatalf("backing bucket = %+v, %v", listing, err)
	}
	if buckets, err := st3.ListBuckets(ctx, &awss3.ListBucketsInput{}); err != nil || len(buckets.Buckets) != 0 {
		t.Errorf("a table's backing bucket shows in ListBuckets: %+v, %v", buckets, err)
	}
	next := aws.ToString(location.WarehouseLocation) + "/metadata/00001-next.metadata.json"
	if _, err := c.UpdateTableMetadataLocation(ctx, &s3tables.UpdateTableMetadataLocationInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders"),
		VersionToken: aws.String("stale"), MetadataLocation: aws.String(next)}); code(err) != "ConflictException" {
		t.Errorf("update with a stale version token = %v", err)
	}
	updated, err := c.UpdateTableMetadataLocation(ctx, &s3tables.UpdateTableMetadataLocationInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders"),
		VersionToken: location.VersionToken, MetadataLocation: aws.String(next)})
	if err != nil || aws.ToString(updated.MetadataLocation) != next || aws.ToString(updated.VersionToken) == aws.ToString(location.VersionToken) {
		t.Fatalf("update = %+v, %v", updated, err)
	}

	tablePolicy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"s3tables:GetTable","Resource":"*"}]}`
	if _, err := c.PutTablePolicy(ctx, &s3tables.PutTablePolicyInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders"), ResourcePolicy: aws.String(tablePolicy)}); err != nil {
		t.Fatal(err)
	}
	if stored, err := c.GetTablePolicy(ctx, &s3tables.GetTablePolicyInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders")}); err != nil || aws.ToString(stored.ResourcePolicy) != tablePolicy {
		t.Errorf("table policy = %+v, %v", stored, err)
	}
	tableMaintenance, err := c.GetTableMaintenanceConfiguration(ctx, &s3tables.GetTableMaintenanceConfigurationInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders")})
	if err != nil || len(tableMaintenance.Configuration) != 3 {
		t.Errorf("default table maintenance = %+v, %v", tableMaintenance, err)
	}
	if _, err := c.PutTableMaintenanceConfiguration(ctx, &s3tables.PutTableMaintenanceConfigurationInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders"),
		Type: types.TableMaintenanceTypeIcebergCompaction, Value: &types.TableMaintenanceConfigurationValue{Status: types.MaintenanceStatusDisabled}}); err != nil {
		t.Fatal(err)
	}
	status, err := c.GetTableMaintenanceJobStatus(ctx, &s3tables.GetTableMaintenanceJobStatusInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders")})
	if err != nil || status.Status["icebergCompaction"].Status != types.JobStatusDisabled {
		t.Errorf("job status = %+v, %v", status, err)
	}

	if _, err := c.TagResource(ctx, &s3tables.TagResourceInput{ResourceArn: table.TableARN, Tags: map[string]string{"env": "dev"}}); err != nil {
		t.Fatal(err)
	}
	tags, err := c.ListTagsForResource(ctx, &s3tables.ListTagsForResourceInput{ResourceArn: table.TableARN})
	if err != nil || tags.Tags["env"] != "dev" {
		t.Errorf("table tags = %+v, %v", tags, err)
	}
	if _, err := c.UntagResource(ctx, &s3tables.UntagResourceInput{ResourceArn: table.TableARN, TagKeys: []string{"env"}}); err != nil {
		t.Fatal(err)
	}
	if tags, _ := c.ListTagsForResource(ctx, &s3tables.ListTagsForResourceInput{ResourceArn: bucket.Arn}); tags == nil || tags.Tags["team"] != "data" {
		t.Errorf("bucket tags = %+v", tags)
	}

	// Renames keep the table; deletes need empty parents.
	if _, err := c.CreateNamespace(ctx, &s3tables.CreateNamespaceInput{TableBucketARN: bucket.Arn, Namespace: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RenameTable(ctx, &s3tables.RenameTableInput{TableBucketARN: bucket.Arn, Namespace: aws.String("sales"), Name: aws.String("orders"),
		NewNamespaceName: aws.String("finance"), NewName: aws.String("invoices")}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.GetTable(ctx, &s3tables.GetTableInput{TableArn: table.TableARN}); err != nil || aws.ToString(got.Name) != "invoices" || got.Namespace[0] != "finance" {
		t.Errorf("renamed table = %+v, %v", got, err)
	}
	if _, err := c.DeleteNamespace(ctx, &s3tables.DeleteNamespaceInput{TableBucketARN: bucket.Arn, Namespace: aws.String("finance")}); code(err) != "ConflictException" {
		t.Errorf("delete of a namespace with tables = %v", err)
	}
	if _, err := c.DeleteTableBucket(ctx, &s3tables.DeleteTableBucketInput{TableBucketARN: bucket.Arn}); code(err) != "ConflictException" {
		t.Errorf("delete of a bucket with tables = %v", err)
	}
	if _, err := c.DeleteTable(ctx, &s3tables.DeleteTableInput{TableBucketARN: bucket.Arn, Namespace: aws.String("finance"), Name: aws.String("invoices"), VersionToken: aws.String("stale")}); code(err) != "ConflictException" {
		t.Errorf("delete with a stale token = %v", err)
	}
	if _, err := c.DeleteTable(ctx, &s3tables.DeleteTableInput{TableBucketARN: bucket.Arn, Namespace: aws.String("finance"), Name: aws.String("invoices")}); err != nil {
		t.Fatal(err)
	}
	if _, err := st3.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String(backing)}); code(err) != "NoSuchBucket" {
		t.Errorf("backing bucket after the table is deleted = %v", err)
	}
	for _, ns := range []string{"finance", "sales"} {
		if _, err := c.DeleteNamespace(ctx, &s3tables.DeleteNamespaceInput{TableBucketARN: bucket.Arn, Namespace: aws.String(ns)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DeleteTableBucket(ctx, &s3tables.DeleteTableBucketInput{TableBucketARN: bucket.Arn}); err != nil {
		t.Fatal(err)
	}
}

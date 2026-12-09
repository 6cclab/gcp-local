package sfn

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

const (
	listResource  = "arn:aws:states:::s3:listObjectsV2"
	getResource   = "arn:aws:states:::s3:getObject"
	putResource   = "arn:aws:states:::s3:putObject"
	maxMapRunKids = 10000
)

// A mapRun is one run of a distributed Map state. It reads the items, starts
// a child workflow execution for each item or batch, and collects the
// results. The parent execution polls it like a task, so it moves only when
// the service ticks.
type mapRun struct {
	owner  *Service
	d      store
	spec   asl.MapRunSpec
	role   string
	source string
	emit   func(string, document)
	parent document

	arn, id, machine, machineArn string
	data                         document
	saved                        string

	phase   string // reading, running, writing, done
	current *s3call
	queue   []*s3call
	drained func(now time.Time)

	raw      []readItem
	keys     []string
	inputs   []any
	sizes    []int
	children []*execution
	started  []bool
	todo     []int // the items to start, in order; next is the position in it
	next     int
	running  []int
	items    int

	// A redriven run keeps the children of the run it continues. awaiting
	// marks those that failed and have not been started again yet. keep holds
	// what a later redrive needs; it is stored with the run once the run has
	// ended without succeeding.
	awaiting []bool
	keep     document

	maxConcurrency   int
	toleratedCount   float64
	toleratedPercent float64
	failure          *asl.Failure
	summary          document
	result           *asl.Result
}

type readItem struct {
	value  any
	source string
}

type s3call struct {
	resource string
	args     document
	then     func(out document) error
	task     asl.Task
}

func (s *Service) startMapRun(e *execution, spec asl.MapRunSpec, now time.Time, emit func(string, document)) asl.Task {
	id := s.uuid()
	label := spec.Label
	if label == "" {
		label = spec.State
	}
	d := e.store
	m := &mapRun{owner: s, d: d, spec: spec, emit: emit, parent: e.data, phase: "reading", id: id, role: asl.String(e.machine, "roleArn"), source: asl.String(e.data, "stateMachineArn")}
	m.machine = asl.String(e.machine, "name") + "/" + label
	m.machineArn = d.arn("stateMachine:" + m.machine)
	m.arn = d.arn("mapRun:" + m.machine + ":" + id)
	m.maxConcurrency = spec.MaxConcurrency
	if spec.HasTolerance {
		m.toleratedCount, m.toleratedPercent = spec.ToleratedCount, spec.ToleratedPercent
	}
	if prior := s.redrivableMapRun(d, e, m.machine); prior != nil && m.resume(prior, now) {
		s.mapRuns[m.arn] = m
		m.refresh()
		emit("MapRunRedriven", document{"mapRunArn": m.arn, "redriveCount": m.data["redriveCount"]})
		return m
	}
	m.data = document{
		"mapRunArn": m.arn, "executionArn": e.data["executionArn"], "stateMachineArn": e.data["stateMachineArn"],
		"status": "RUNNING", "startDate": numberTime(now),
	}
	s.mapRuns[m.arn] = m
	m.refresh()
	emit("MapRunStarted", document{"mapRunArn": m.arn})
	m.drained = m.prepare
	if spec.Reader == nil {
		for _, item := range spec.Items {
			m.raw = append(m.raw, readItem{item, "STATE_DATA"})
		}
	} else {
		m.startReader()
	}
	return m
}

// redrivableMapRun finds the Map Run of this Map state that the execution's
// redrive continues: the latest one that ended without succeeding and was
// not yet redriven by this redrive.
func (s *Service) redrivableMapRun(d store, e *execution, machine string) document {
	redrives := asl.Number(e.data["redriveCount"])
	if redrives == 0 {
		return nil
	}
	rows, err := d.list("maprun")
	if err != nil {
		return nil
	}
	var found document
	for _, row := range rows {
		if row["executionArn"] != e.data["executionArn"] || row["_state"] != machine || row["status"] == "SUCCEEDED" || row["status"] == "RUNNING" ||
			asl.Number(row["redriveCount"]) >= redrives || row["_inputs"] == nil {
			continue
		}
		if found == nil || asl.Number(row["startDate"]) >= asl.Number(found["startDate"]) {
			found = row
		}
	}
	return found
}

// resume turns m into the continuation of a Map Run that did not succeed: the
// same ARN and items, the succeeded children kept, and the others to start
// again. It reports false when the stored run cannot be continued.
func (m *mapRun) resume(prior document, now time.Time) bool {
	inputs, _ := prior["_inputs"].([]any)
	kids, _ := prior["_children"].([]any)
	sizes, _ := prior["_sizes"].([]any)
	if len(inputs) == 0 || len(kids) != len(inputs) || len(sizes) != len(inputs) {
		return false
	}
	m.inputs, m.items = inputs, int(asl.Number(prior["_items"]))
	m.children = make([]*execution, len(inputs))
	m.started = make([]bool, len(inputs))
	m.awaiting = make([]bool, len(inputs))
	m.sizes = make([]int, len(inputs))
	for index := range inputs {
		m.sizes[index] = int(asl.Number(sizes[index]))
		arn, _ := kids[index].(string)
		if arn != "" {
			if data, err := m.d.get("execution", arn); err == nil {
				m.children[index], m.started[index] = &execution{store: m.d, data: data}, true
				if data["status"] == "SUCCEEDED" {
					continue
				}
				m.awaiting[index] = true
			}
		}
		m.todo = append(m.todo, index)
	}
	m.arn, m.id = asl.String(prior, "mapRunArn"), asl.String(prior, "_id")
	m.keep = document{}
	m.data = document{}
	for key, value := range prior {
		if strings.HasPrefix(key, "_") {
			m.keep[key] = value
		} else {
			m.data[key] = value
		}
	}
	m.data["status"] = "RUNNING"
	delete(m.data, "stopDate")
	m.data["redriveCount"] = int(asl.Number(prior["redriveCount"])) + 1
	m.data["redriveDate"] = numberTime(now)
	m.phase = "running"
	return true
}

// remember stores what a redrive of this run needs. Awaiting children that
// were never started again stay as the failed children they are.
func (m *mapRun) remember() {
	if m.children == nil {
		return
	}
	kids := make([]any, len(m.inputs))
	sizes := make([]any, len(m.inputs))
	for index := range m.inputs {
		kids[index], sizes[index] = "", m.sizes[index]
		if m.started[index] && m.children[index] != nil {
			kids[index] = m.children[index].data["executionArn"]
		}
	}
	m.awaiting = nil
	m.keep = document{"_state": m.machine, "_id": m.id, "_inputs": m.inputs, "_sizes": sizes, "_children": kids, "_items": m.items}
	m.saved = ""
}

func (m *mapRun) Cancel() {
	if m.phase == "done" {
		return
	}
	if m.current != nil && m.current.task != nil {
		m.current.task.Cancel()
	}
	now := m.owner.now()
	for _, index := range m.running {
		if child := m.children[index]; child.data["status"] == "RUNNING" {
			m.owner.finish(child, now, "ABORTED", "ExecutionAborted", &asl.Failure{Cause: "The parent execution stopped."}, nil)
			_ = m.owner.save(child)
		}
	}
	m.running = nil
	m.data["status"] = "ABORTED"
	m.data["stopDate"] = numberTime(now)
	m.emit("MapRunAborted", document{})
	m.phase = "done"
	m.remember()
	m.refresh()
	delete(m.owner.mapRuns, m.arn)
}

func (m *mapRun) Poll(now time.Time) (asl.Result, bool) {
	for range 1000 {
		if m.result != nil || m.phase == "done" {
			break
		}
		var progressed bool
		if m.phase == "running" {
			progressed = m.pollChildren(now)
		} else {
			progressed = m.pollCalls(now)
		}
		if !progressed {
			break
		}
	}
	m.refresh()
	if m.result != nil {
		return *m.result, true
	}
	return asl.Result{}, false
}

// The S3 calls: reading the items first, writing the results last.

func (m *mapRun) push(resource string, args document, then func(document) error) {
	m.queue = append(m.queue, &s3call{resource: resource, args: args, then: then})
}

func (m *mapRun) pollCalls(now time.Time) bool {
	if m.current == nil {
		if len(m.queue) == 0 {
			m.drained(now)
			return true
		}
		m.current, m.queue = m.queue[0], m.queue[1:]
		m.current.task = m.owner.startTask(m.d, m.role, m.source, m.current.resource, "", m.current.args, 0, 0, now, func(string, document) {})
	}
	result, ready := m.current.task.Poll(now)
	if !ready {
		return false
	}
	call := m.current
	m.current = nil
	code := "States.ItemReaderFailed"
	if m.phase == "writing" {
		code = "States.ResultWriterFailed"
	}
	if result.Failure != nil {
		m.finish(now, &asl.Failure{Error: code, Cause: result.Failure.Error + ": " + result.Failure.Cause})
		return true
	}
	out, _ := result.Value.(document)
	if err := call.then(out); err != nil {
		m.finish(now, &asl.Failure{Error: code, Cause: err.Error()})
	}
	return true
}

func (m *mapRun) startReader() {
	reader := m.spec.Reader
	args := maps.Clone(reader.Arguments)
	if args == nil {
		args = document{}
	}
	switch reader.Resource {
	case listResource:
		m.list(args, "")
	default:
		m.fetch(args, func(body []byte) error {
			if reader.ManifestType == "ATHENA_DATA" {
				return m.readAthenaManifest(body)
			}
			if reader.InputType == "MANIFEST" {
				return m.readManifest(body)
			}
			items, err := m.parse(body)
			m.add(items, args)
			return err
		})
	}
}

func (m *mapRun) add(items []any, args document) {
	source := "S3://" + fmt.Sprint(args["Bucket"]) + "/" + fmt.Sprint(args["Key"])
	for _, item := range items {
		m.raw = append(m.raw, readItem{item, source})
	}
}

func (m *mapRun) parse(body []byte) ([]any, error) {
	return m.parseAs(m.spec.Reader.InputType, body)
}

func (m *mapRun) parseAs(inputType string, body []byte) ([]any, error) {
	reader := m.spec.Reader
	switch inputType {
	case "CSV":
		return parseCSV(body, reader.Delimiter, reader.HeaderLocation, reader.Headers)
	case "PARQUET":
		return parseParquet(body)
	case "JSON":
		return parseJSONItems(body, reader.ItemsPointer)
	case "JSONL":
		return parseJSONL(body)
	}
	return nil, fmt.Errorf("The InputType %q is not supported", reader.InputType)
}

// fetch reads an object and hands its (decompressed) bytes on.
func (m *mapRun) fetch(args document, then func([]byte) error) {
	m.push(getResource, args, func(out document) error {
		var body []byte
		if text, ok := out["Body"].(string); ok {
			decoded, err := base64.StdEncoding.DecodeString(text)
			if err != nil {
				decoded = []byte(text)
			}
			body = decoded
		}
		body, err := decompress(fmt.Sprint(args["Key"]), body)
		if err != nil {
			return err
		}
		return then(body)
	})
}

func (m *mapRun) list(args document, token string) {
	page := maps.Clone(args)
	if token != "" {
		page["ContinuationToken"] = token
	}
	m.push(listResource, page, func(out document) error {
		for _, object := range asl.Objects(out["Contents"]) {
			if m.spec.Reader.Transformation == "LOAD_AND_FLATTEN" {
				if key := asl.String(object, "Key"); !strings.HasSuffix(key, "/") {
					m.keys = append(m.keys, key)
				}
				continue
			}
			m.raw = append(m.raw, readItem{object, "S3://" + fmt.Sprint(args["Bucket"]) + "/" + asl.String(object, "Key")})
		}
		if next := asl.String(out, "NextContinuationToken"); out["IsTruncated"] == true && next != "" {
			m.list(args, next)
			return nil
		}
		for _, key := range m.keys {
			object := document{"Bucket": args["Bucket"], "Key": key}
			m.fetch(object, func(body []byte) error {
				items, err := m.parse(body)
				m.add(items, object)
				return err
			})
		}
		return nil
	})
}

func (m *mapRun) readManifest(body []byte) error {
	manifest, err := parseInventoryManifest(body)
	if err != nil {
		return err
	}
	for _, key := range manifest.Files {
		object := document{"Bucket": manifest.Bucket, "Key": key}
		m.fetch(object, func(body []byte) error {
			items, err := parseCSV(body, "COMMA", "GIVEN", manifest.Schema)
			m.add(items, object)
			return err
		})
	}
	return nil
}

// readAthenaManifest reads the data files an Athena manifest names. Their
// format is the InputType (CSV, JSONL, JSON or PARQUET); with MANIFEST, or none,
// a .parquet name means Parquet and anything else CSV.
func (m *mapRun) readAthenaManifest(body []byte) error {
	files, err := parseAthenaManifest(body)
	if err != nil {
		return err
	}
	for _, file := range files {
		object := document{"Bucket": file.Bucket, "Key": file.Key}
		inputType := m.spec.Reader.InputType
		if inputType == "MANIFEST" || inputType == "" {
			inputType = "CSV"
			if strings.HasSuffix(strings.TrimSuffix(file.Key, ".gz"), ".parquet") {
				inputType = "PARQUET"
			}
		}
		m.fetch(object, func(body []byte) error {
			items, err := m.parseAs(inputType, body)
			m.add(items, object)
			return err
		})
	}
	return nil
}

// prepare runs when every item is read: it shapes them and starts the run.
func (m *mapRun) prepare(now time.Time) {
	if reader := m.spec.Reader; reader != nil && reader.MaxItems > 0 && len(m.raw) > reader.MaxItems {
		m.raw = m.raw[:reader.MaxItems]
	}
	selected := make([]any, len(m.raw))
	for i, item := range m.raw {
		value, err := m.spec.Select(i, item.value, item.source)
		if err != nil {
			m.finish(now, asl.FailureFor(err))
			return
		}
		selected[i] = value
	}
	m.items = len(selected)
	m.inputs = selected
	m.sizes = slices.Repeat([]int{1}, len(selected))
	if m.spec.Batcher == nil {
		for i, input := range selected {
			if err := asl.CheckItemInput(m.spec.State, i, input); err != nil {
				m.finish(now, asl.FailureFor(err))
				return
			}
		}
	}
	if batcher := m.spec.Batcher; batcher != nil {
		batches, err := batchItems(selected, batcher.MaxItems, batcher.MaxBytes, batcher.BatchInput)
		if err != nil {
			m.finish(now, &asl.Failure{Error: "States.ItemBatcherFailed", Cause: err.Error()})
			return
		}
		m.inputs = batches
		m.sizes = make([]int, len(batches))
		for i, batch := range batches {
			m.sizes[i] = len(batch.(map[string]any)["Items"].([]any))
		}
	}
	m.children = make([]*execution, len(m.inputs))
	m.started = make([]bool, len(m.inputs))
	m.todo = make([]int, len(m.inputs))
	for index := range m.todo {
		m.todo[index] = index
	}
	m.phase = "running"
}

func (m *mapRun) limit() int {
	if m.maxConcurrency <= 0 {
		return maxMapRunKids
	}
	return m.maxConcurrency
}

// pollChildren collects the children that finished and starts more.
func (m *mapRun) pollChildren(now time.Time) bool {
	progressed := false
	pending := m.running[:0]
	for _, index := range m.running {
		if m.children[index].data["status"] == "RUNNING" {
			pending = append(pending, index)
			continue
		}
		progressed = true
	}
	m.running = pending
	if failed := m.counts(false)["failed"]; m.exceeded(failed) {
		m.abortRest(now)
		m.finish(now, &asl.Failure{Error: "States.ExceedToleratedFailureThreshold", Cause: "The Map Run failed because the number of failed items exceeded the tolerated failure threshold."})
		return true
	}
	for len(m.running) < m.limit() && m.next < len(m.todo) {
		index := m.todo[m.next]
		if err := m.startChild(index, now); err != nil {
			m.abortRest(now)
			m.finish(now, asl.FailureFor(err))
			return true
		}
		m.running = append(m.running, index)
		m.next++
		progressed = true
	}
	if len(m.running) == 0 && m.next == len(m.todo) {
		m.finish(now, nil)
		return true
	}
	return progressed
}

func (m *mapRun) exceeded(failed int) bool {
	return asl.ToleranceExceeded(failed, m.items, m.toleratedCount, m.toleratedPercent)
}

func (m *mapRun) startChild(index int, now time.Time) error {
	s := m.owner
	if m.awaiting != nil && m.awaiting[index] {
		// A failed Standard child is redriven in place. An Express one cannot
		// be, so it runs again as a new execution.
		m.awaiting[index] = false
		old := m.children[index].data
		if machine, _ := old["_machine"].(document); machine["type"] != "EXPRESS" {
			child, err := s.revive(m.d, old, now)
			if err != nil {
				return err
			}
			m.children[index] = child
			return s.save(child)
		}
	}
	name := s.uuid()
	kind := m.spec.ExecutionType
	machine := document{"name": m.machine, "type": kind, "definition": jsonString(m.spec.Processor), "roleArn": m.role, "_baseArn": m.machineArn}
	arn := m.d.arn("execution:" + m.machine + ":" + name)
	if kind == "EXPRESS" {
		arn = m.d.arn("express:" + m.machine + ":" + name + ":" + s.uuid())
	}
	input := m.inputs[index]
	data := document{
		"executionArn": arn, "name": name, "stateMachineArn": m.machineArn, "status": "RUNNING", "startDate": numberTime(now),
		"input": jsonString(input), "inputDetails": document{"included": true}, "mapRunArn": m.arn, "itemCount": m.sizes[index],
	}
	child := &execution{store: m.d, data: data, machine: machine, history: []document{}, dirty: true}
	if err := s.initRun(child, input, now); err != nil {
		return err
	}
	child.event(now, "ExecutionStarted", document{"input": input, "roleArn": m.role})
	m.children[index] = child
	m.started[index] = true
	s.active[arn] = child
	s.advance(child, now)
	return s.save(child)
}

func (m *mapRun) abortRest(now time.Time) {
	for _, index := range m.running {
		if child := m.children[index]; child.data["status"] == "RUNNING" {
			m.owner.finish(child, now, "ABORTED", "ExecutionAborted", &asl.Failure{Cause: "The Map Run failed."}, nil)
			_ = m.owner.save(child)
		}
	}
	m.running = nil
}

// counts tallies items (or child executions) by state, for DescribeMapRun and
// the failure threshold.
func (m *mapRun) counts(executions bool) map[string]int {
	out := map[string]int{"pending": 0, "pendingRedrive": 0, "running": 0, "succeeded": 0, "failed": 0, "timedOut": 0, "aborted": 0, "total": 0}
	for index, input := range m.inputs {
		_ = input
		weight := m.sizes[index]
		if executions {
			weight = 1
		}
		out["total"] += weight
		switch {
		case m.awaiting != nil && m.awaiting[index]:
			out["pendingRedrive"] += weight
			continue
		case index >= len(m.started) || !m.started[index]: // the run failed before it started any child
			out["pending"] += weight
			continue
		}
		switch m.children[index].data["status"] {
		case "RUNNING":
			out["running"] += weight
		case "SUCCEEDED":
			out["succeeded"] += weight
		case "TIMED_OUT":
			out["timedOut"] += weight
			out["failed"] += weight
		case "ABORTED":
			out["aborted"] += weight
			out["failed"] += weight
		default:
			out["failed"] += weight
		}
	}
	return out
}

// finish ends the run. With a ResultWriter it first writes the results, then
// completes with the failure or the Map state's output.
func (m *mapRun) finish(now time.Time, failure *asl.Failure) {
	if m.phase == "writing" || m.children == nil {
		// A write failed, or the run never got as far as starting children.
		m.complete(now, failure, nil)
		return
	}
	var children []document
	var pending []any
	for index := range m.inputs {
		if m.started[index] {
			children = append(children, m.children[index].data)
		} else {
			pending = append(pending, m.inputs[index])
		}
	}
	writer := m.spec.Writer
	switch {
	case writer == nil:
		m.complete(now, failure, transformResults("COMPACT", children))
	case writer.Resource == "":
		m.complete(now, failure, transformResults(writer.Transformation, children))
	default:
		m.failure = failure
		m.write(children, pending)
	}
}

// write queues the ResultWriter files: one per outcome, then the manifest.
func (m *mapRun) write(children []document, pending []any) {
	writer := m.spec.Writer
	bucket := fmt.Sprint(writer.Arguments["Bucket"])
	dir := strings.Trim(fmt.Sprint(valueOrEmpty(writer.Arguments["Prefix"])), "/")
	if dir != "" {
		dir += "/"
	}
	dir += m.id + "/"
	extension := ".json"
	if writer.OutputType == "JSONL" {
		extension = ".jsonl"
	}
	var succeeded, failed []document
	for _, data := range children {
		if data["status"] == "SUCCEEDED" {
			succeeded = append(succeeded, data)
		} else {
			failed = append(failed, data)
		}
	}
	files := document{"SUCCEEDED": []document{}, "FAILED": []document{}, "PENDING": []document{}}
	put := func(kind string, values []any) {
		if len(values) == 0 {
			return
		}
		key := dir + kind + "_0" + extension
		body := encodeResults(values, writer.OutputType)
		files[kind] = []document{{"Key": key, "Size": len(body)}}
		m.push(putResource, document{"Bucket": bucket, "Key": key, "Body": base64.StdEncoding.EncodeToString(body)}, func(document) error { return nil })
	}
	put("SUCCEEDED", transformResults(writer.Transformation, succeeded))
	put("FAILED", transformResults("NONE", failed))
	var waiting []any
	for _, input := range pending {
		waiting = append(waiting, document{"Input": jsonString(input), "Status": "PENDING"})
	}
	put("PENDING", waiting)
	manifest, _ := json.Marshal(document{"DestinationBucket": bucket, "MapRunArn": m.arn, "ResultFiles": files})
	manifestKey := dir + "manifest.json"
	m.push(putResource, document{"Bucket": bucket, "Key": manifestKey, "Body": base64.StdEncoding.EncodeToString(manifest)}, func(document) error { return nil })
	m.summary = document{"MapRunArn": m.arn, "ResultWriterDetails": document{"Bucket": bucket, "Key": manifestKey}}
	m.phase = "writing"
	m.drained = func(now time.Time) { m.complete(now, m.failure, m.summary) }
}

func valueOrEmpty(value any) any {
	if value == nil {
		return ""
	}
	return value
}

// complete records the Map Run's end state and the Map state's result.
func (m *mapRun) complete(now time.Time, failure *asl.Failure, value any) {
	if m.phase == "done" {
		return
	}
	m.phase = "done"
	m.data["stopDate"] = numberTime(now)
	delete(m.owner.mapRuns, m.arn)
	if failure != nil {
		m.data["status"] = "FAILED"
		m.remember()
		m.result = &asl.Result{Failure: failure}
		m.emit("MapRunFailed", document{"error": failure.Error, "cause": failure.Cause})
		return
	}
	m.data["status"] = "SUCCEEDED"
	m.awaiting, m.keep, m.saved = nil, nil, ""
	m.emit("MapRunSucceeded", document{})
	m.result = &asl.Result{Value: value}
}

// refresh stores the Map Run when anything DescribeMapRun reports has changed.
func (m *mapRun) refresh() {
	itemCounts, executionCounts := m.counts(false), m.counts(true)
	resultsWritten := 0
	if m.phase == "done" && m.summary != nil && m.data["status"] == "SUCCEEDED" {
		resultsWritten = itemCounts["succeeded"] + itemCounts["failed"]
	}
	for _, counts := range []map[string]int{itemCounts, executionCounts} {
		counts["resultsWritten"], counts["failuresNotRedrivable"] = resultsWritten, 0
	}
	m.data["itemCounts"], m.data["executionCounts"] = itemCounts, executionCounts
	m.data["maxConcurrency"] = m.maxConcurrency
	m.data["toleratedFailureCount"] = int(math.Min(m.toleratedCount, math.MaxInt32))
	m.data["toleratedFailurePercentage"] = m.toleratedPercent
	snapshot := jsonString(m.data)
	if snapshot == m.saved {
		return
	}
	stored := m.data
	if m.keep != nil {
		stored = maps.Clone(m.data)
		maps.Copy(stored, m.keep)
	}
	if err := m.d.put("maprun", m.arn, stored); err == nil {
		m.saved = snapshot
	}
}

func (s *Service) registerMapRuns() {
	s.registerStored("DescribeMapRun", s.describeMapRun)
	s.registerStored("ListMapRuns", s.listMapRuns)
	s.registerStored("UpdateMapRun", s.updateMapRun)
}

var mapRunFields = []string{"mapRunArn", "executionArn", "status", "startDate", "stopDate", "maxConcurrency", "toleratedFailurePercentage", "toleratedFailureCount", "itemCounts", "executionCounts", "redriveCount", "redriveDate"}

// stored returns a Map Run as the API shows it. One that was running when
// aws-local stopped never finished.
func (s *Service) storedMapRun(d store, arn string) (document, error) {
	data, err := d.get("maprun", arn)
	if err != nil {
		return nil, err
	}
	if data["status"] == "RUNNING" && s.mapRuns[arn] == nil {
		data["status"] = "ABORTED"
	}
	return data, nil
}

func (s *Service) describeMapRun(d store, in document) (document, error) {
	data, err := s.storedMapRun(d, asl.String(in, "mapRunArn"))
	if err != nil {
		return nil, err
	}
	return selectFields(data, mapRunFields...), nil
}

func (s *Service) listMapRuns(d store, in document) (document, error) {
	executionArn := asl.String(in, "executionArn")
	if _, err := d.get("execution", executionArn); err != nil {
		return nil, err
	}
	rows, err := d.list("maprun")
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(row document) bool { return row["executionArn"] != executionArn })
	slices.SortStableFunc(rows, func(a, b document) int {
		return int(asl.Number(a["startDate"])*1000) - int(asl.Number(b["startDate"])*1000)
	})
	for i, row := range rows {
		rows[i] = selectFields(row, "executionArn", "mapRunArn", "stateMachineArn", "startDate", "stopDate")
	}
	return page(in, "mapRuns", rows)
}

func (s *Service) updateMapRun(d store, in document) (document, error) {
	arn := asl.String(in, "mapRunArn")
	data, err := s.storedMapRun(d, arn)
	if err != nil {
		return nil, err
	}
	live := s.mapRuns[arn]
	if value, ok := in["maxConcurrency"]; ok {
		number, valid := value.(float64)
		if !valid || number < 0 || number > maxMapRunKids || number != math.Trunc(number) {
			return nil, problem("ValidationException", "maxConcurrency must be an integer from 0 to %d.", maxMapRunKids)
		}
		if live != nil {
			live.maxConcurrency = int(number)
		}
		data["maxConcurrency"] = int(number)
	}
	if value, ok := in["toleratedFailurePercentage"]; ok {
		number, valid := value.(float64)
		if !valid || number < 0 || number > 100 {
			return nil, problem("ValidationException", "toleratedFailurePercentage must be a number from 0 to 100.")
		}
		if live != nil {
			live.toleratedPercent = number
		}
		data["toleratedFailurePercentage"] = number
	}
	if value, ok := in["toleratedFailureCount"]; ok {
		number, valid := value.(float64)
		if !valid || number < 0 || number != math.Trunc(number) {
			return nil, problem("ValidationException", "toleratedFailureCount must be a nonnegative integer.")
		}
		if live != nil {
			live.toleratedCount = number
		}
		data["toleratedFailureCount"] = int(number)
	}
	if live != nil {
		live.refresh()
		return nil, nil
	}
	return nil, d.put("maprun", arn, data)
}

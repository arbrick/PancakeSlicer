package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OrcaSlicer/OrcaSlicer/server/resolve"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/contract-out")

//go:embed testdata/schemas/orca-native-context.v2.schema.json
var nativeContextSchema []byte

//go:embed testdata/schemas/destination-send.v1.schema.json
var destinationSchema []byte

const testHandoff = "7e2c9a41d0b84f6a93e15c27b8d40f63"
const testToken = "secret_token_value"

func schemaProblem(root, schema map[string]any, value any, at string) string {
	if ref, ok := schema["$ref"].(string); ok {
		name, local := strings.CutPrefix(ref, "#/$defs/")
		if !local {
			return ""
		}
		return schemaProblem(root, root["$defs"].(map[string]any)[name].(map[string]any), value, at)
	}
	sub := func(s, v any, path string) string { return schemaProblem(root, s.(map[string]any), v, path) }
	if choices, ok := schema["oneOf"].([]any); ok {
		matched, problems := 0, []string{}
		for _, choice := range choices {
			if p := sub(choice, value, at); p == "" {
				matched++
			} else {
				problems = append(problems, p)
			}
		}
		if matched != 1 {
			return at + ": oneOf " + strings.Join(problems, "; ")
		}
	}
	if all, ok := schema["allOf"].([]any); ok {
		for _, part := range all {
			if p := sub(part, value, at); p != "" {
				return p
			}
		}
	}
	if condition, ok := schema["if"]; ok && sub(condition, value, at) == "" {
		if p := sub(schema["then"], value, at); p != "" {
			return p
		}
	}
	kind := "null"
	switch v := value.(type) {
	case bool:
		kind = "boolean"
	case string:
		kind = "string"
	case float64:
		kind = "number"
		if v == float64(int64(v)) {
			kind = "integer"
		}
	case []any:
		kind = "array"
	case map[string]any:
		kind = "object"
	}
	if want, ok := schema["type"]; ok {
		list, many := want.([]any)
		if !many {
			list = []any{want}
		}
		if !slices.Contains(list, any(kind)) && !(kind == "integer" && slices.Contains(list, any("number"))) {
			return at + ": type " + kind
		}
	}
	if c, ok := schema["const"]; ok && !reflect.DeepEqual(c, value) {
		return at + ": const"
	}
	if e, ok := schema["enum"].([]any); ok && !slices.ContainsFunc(e, func(x any) bool { return reflect.DeepEqual(x, value) }) {
		return at + ": enum"
	}
	limit := func(key string, n float64, upper bool) bool {
		bound, ok := schema[key].(float64)
		return ok && (upper && n > bound || !upper && n < bound)
	}
	switch v := value.(type) {
	case string:
		n := float64(utf8.RuneCountInString(v))
		if limit("maxLength", n, true) || limit("minLength", n, false) {
			return at + ": length"
		}
		if p, ok := schema["pattern"].(string); ok && !regexp.MustCompile(strings.ReplaceAll(p, `\u0000-\u001f`, `\x00-\x1f`)).MatchString(v) {
			return at + ": pattern"
		}
	case float64:
		if limit("maximum", v, true) || limit("minimum", v, false) {
			return at + ": range"
		}
	case []any:
		if limit("maxItems", float64(len(v)), true) || limit("minItems", float64(len(v)), false) {
			return at + ": items"
		}
		if items, ok := schema["items"]; ok {
			for _, item := range v {
				if p := sub(items, item, at+"[]"); p != "" {
					return p
				}
			}
		}
	case map[string]any:
		if limit("maxProperties", float64(len(v)), true) {
			return at + ": properties"
		}
		if required, ok := schema["required"].([]any); ok {
			for _, name := range required {
				if _, present := v[name.(string)]; !present {
					return at + ": missing " + name.(string)
				}
			}
		}
		properties, _ := schema["properties"].(map[string]any)
		for name, item := range v {
			if names, ok := schema["propertyNames"]; ok {
				if p := sub(names, name, at+"."+name); p != "" {
					return p
				}
			}
			rule, known := properties[name]
			if !known {
				switch extra := schema["additionalProperties"].(type) {
				case bool:
					if !extra {
						return at + ": unexpected " + name
					}
					continue
				case map[string]any:
					rule = extra
				default:
					continue
				}
			}
			if p := sub(rule, item, at+"."+name); p != "" {
				return p
			}
		}
	}
	return ""
}

func checkSchema(t *testing.T, raw, document []byte) map[string]any {
	t.Helper()
	var schema, value map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(document, &value); err != nil {
		t.Fatalf("%v in %s", err, document)
	}
	if p := schemaProblem(schema, schema, value, "$"); p != "" {
		t.Fatalf("schema: %s in %s", p, document)
	}
	return value
}

func golden(t *testing.T, name string, document []byte) {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, bytes.TrimSpace(document), "", "  "); err != nil {
		t.Fatal(err)
	}
	out.WriteByte('\n')
	path := filepath.Join("testdata", "contract-out", name+".json")
	if *updateGolden {
		if err := os.WriteFile(path, out.Bytes(), 0644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(want, out.Bytes()) {
		t.Fatalf("%s differs (%v):\n%s", path, err, out.Bytes())
	}
}

type received struct {
	fields   map[string]string
	filename string
	file     string
	auth     string
	context  map[string]any
}

type fakeReceiver struct {
	*httptest.Server
	got    []received
	answer func(w http.ResponseWriter, r *http.Request)
}

func newReceiver(t *testing.T) *fakeReceiver {
	f := &fakeReceiver{}
	seen := map[string]bool{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/ingest/orca" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.ContentLength <= 0 {
			t.Error("no content length")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		got := received{fields: map[string]string{}, auth: r.Header.Get("Authorization")}
		for name, values := range r.MultipartForm.Value {
			if !slices.Contains([]string{"native_context", "submission_id", "model_name", "collection", "tags", "revision_label", "revision_notes", "revision_status"}, name) || len(values) != 1 {
				t.Errorf("unexpected field %s", name)
			}
			got.fields[name] = values[0]
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		data, _ := io.ReadAll(file)
		got.file, got.filename = string(data), header.Filename
		var schema map[string]any
		_ = json.Unmarshal(nativeContextSchema, &schema)
		if err := json.Unmarshal([]byte(got.fields["native_context"]), &got.context); err != nil {
			t.Error(err)
		}
		if p := schemaProblem(schema, schema, got.context, "$"); p != "" || got.context["version"] != float64(2) {
			t.Errorf("native_context: %s", p)
		}
		f.got = append(f.got, got)
		if f.answer != nil {
			f.answer(w, r)
			return
		}
		id := got.fields["submission_id"]
		writeJSON(w, 202, map[string]any{"job_id": "job-1", "duplicate": seen[id]})
		seen[id] = true
	}))
	t.Cleanup(f.Close)
	return f
}

type destinationHarness struct {
	t       *testing.T
	jobs    *JobManager
	handler http.Handler
}

func newDestinationHarness(t *testing.T, destinations ...destination) *destinationHarness {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{DataDir: filepath.Join(dir, "data"), JobRoot: filepath.Join(dir, "jobs"), Resources: dir, StaticDir: dir,
		MaxUploadSize: 1 << 20, UploadMinRate: 1, Destinations: destinations, Options: cacheResponse([]byte("{}"))}
	jobs, err := NewJobManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Shutdown)
	return &destinationHarness{t: t, jobs: jobs, handler: NewServer(cfg, jobs, &resolve.Catalog{})}
}

const testRecord = `{"statistics":{"total_weight_g":4.6,"total_used_filament_mm":1540,"per_extruder":[{"extruder_id":1,"used_filament_g":4.6,"used_filament_mm":1540}]},"text_summary":{"estimated_time_s":"1145.6"}}`

func (h *destinationHarness) job(change func(*Job)) *Job {
	h.t.Helper()
	sub := &submittedConfig{}
	sub.Profiles.Printer = &resolve.Preset{Config: map[string]json.RawMessage{"printer_model": json.RawMessage(`"Test Printer"`), "nozzle_diameter": json.RawMessage(`["0.4","0.4"]`)}}
	sub.Profiles.Filaments = []*resolve.Preset{nil, {Config: map[string]json.RawMessage{"filament_type": json.RawMessage(`["PETG"]`)}}}
	j := &Job{ID: strings.Repeat("a", 32), Dir: h.t.TempDir(), state: StateDone, changed: make(chan struct{}), slice: json.RawMessage(testRecord),
		Request: JobRequest{Output: "gcode", Files: []string{"Cube.stl"}, Submission: sub,
			Library: &resolve.Request{Printer: "Printer A", Print: "0.20 Standard", Filaments: []string{"Generic PLA", "Generic PETG"}}}}
	if change != nil {
		change(j)
	}
	if err := os.MkdirAll(filepath.Join(j.Dir, "out"), 0700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(j.OutputPath(j.Request.Output), []byte("G28\n"), 0600); err != nil {
		h.t.Fatal(err)
	}
	h.jobs.mu.Lock()
	h.jobs.jobs[j.ID] = j
	h.jobs.mu.Unlock()
	return j
}

func (h *destinationHarness) request(method, path, body string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "localhost"
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), testToken) {
		h.t.Errorf("token echoed: %s", w.Body)
	}
	return w
}

func (h *destinationHarness) send(j *Job, body string) *httptest.ResponseRecorder {
	return h.request("POST", "/api/jobs/"+j.ID+"/send-to/library", body)
}

func libraryDestination(url string) destination {
	return destination{ID: "library", Kind: destinationKindIngest, URL: url, PublicURL: "http://library.example:3000", Token: testToken,
		Label: "Library", Printers: []string{"Test Printer*"}, Timeout: 5 * time.Second}
}

func wantFailure(t *testing.T, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != status || body["code"] != code {
		t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, status, code)
	}
	return body
}

func TestSubmissionIDVectors(t *testing.T) {
	const output = "2c13ee7c2591901cde4152b3a0f4130f74c6828d11e4d2cb0141cdcb00ac4c68"
	for _, v := range []struct{ destination, handoff, want string }{
		{"library", testHandoff, "9b702265fe6c5d327b52082e51d6795f007581d4a6f0db7069bdd8b1b0a3f3ba"},
		{"library", "", "c82868f7408a85b98d3a629c193b5ad595e1255f3e13ca882bdaf68328ded422"},
		{"catalog", testHandoff, "20a5fe858ba022d1af6eb0588a8a5e7f81422393d72b7fa30d1222bda330f9e9"},
	} {
		if got := submissionID(v.destination, v.handoff, output); got != v.want {
			t.Errorf("%s/%s: %s", v.destination, v.handoff, got)
		}
	}
}

func TestLoadDestinations(t *testing.T) {
	t.Setenv("ORCA_WEB_DESTINATIONS", "")
	if got, err := loadDestinations(); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	t.Setenv("ORCA_WEB_DESTINATIONS", "library, my-shelf")
	t.Setenv("ORCA_WEB_DEST_LIBRARY_URL", "http://library:8000/")
	t.Setenv("ORCA_WEB_DEST_MY_SHELF_URL", "https://shelf.example")
	t.Setenv("ORCA_WEB_DEST_MY_SHELF_PUBLIC_URL", "http://localhost:3000")
	t.Setenv("ORCA_WEB_DEST_MY_SHELF_PRINTERS", "A*, B?")
	t.Setenv("ORCA_WEB_DEST_MY_SHELF_TIMEOUT", "3s")
	t.Setenv("ORCA_WEB_DEST_MY_SHELF_COLLECTION", "Inbox")
	got, err := loadDestinations()
	if err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	if got[0].URL != "http://library:8000" || got[0].PublicURL != got[0].URL || got[0].Label != "library" || got[0].Kind != "orca-ingest" || got[0].Timeout != 2*time.Minute {
		t.Errorf("defaults: %+v", got[0])
	}
	if got[1].PublicURL != "http://localhost:3000" || !slices.Equal(got[1].Printers, []string{"A*", "B?"}) || got[1].Timeout != 3*time.Second || got[1].Collection != "Inbox" {
		t.Errorf("overrides: %+v", got[1])
	}
	for _, bad := range []string{"ftp://library", "library:8000", "http://user:pw@library", ""} {
		t.Setenv("ORCA_WEB_DEST_LIBRARY_URL", bad)
		if _, err := loadDestinations(); err == nil {
			t.Errorf("accepted URL %q", bad)
		}
	}
	t.Setenv("ORCA_WEB_DEST_LIBRARY_URL", "http://library")
	for _, bad := range []string{"Library", "library,library", "a,b,c,d,e,f,g,h,i"} {
		t.Setenv("ORCA_WEB_DESTINATIONS", bad)
		for _, id := range "ABCDEFGHI" {
			t.Setenv("ORCA_WEB_DEST_"+string(id)+"_URL", "http://x")
		}
		if _, err := loadDestinations(); err == nil {
			t.Errorf("accepted ids %q", bad)
		}
	}
}

func TestListDestinations(t *testing.T) {
	empty := newDestinationHarness(t).request("GET", "/api/destinations", "")
	if empty.Code != 200 || strings.TrimSpace(empty.Body.String()) != `{"destinations":[]}` {
		t.Fatal(empty.Code, empty.Body)
	}
	h := newDestinationHarness(t, libraryDestination("http://library:8000"))
	for _, path := range []string{"/api/destinations", "/api/v1/destinations"} {
		w := h.request("GET", path, "")
		checkSchema(t, destinationSchema, w.Body.Bytes())
		if strings.Contains(w.Body.String(), "library:8000") {
			t.Fatal("internal URL listed")
		}
		golden(t, "destination-send.v1.list", w.Body.Bytes())
	}
}

func TestSendToDestination(t *testing.T) {
	t.Setenv("ORCA_BUILD_REVISION", "0123456789abcdef")
	receiver := newReceiver(t)
	d := libraryDestination(receiver.URL)
	d.Collection = "Inbox"
	h := newDestinationHarness(t, d)
	j := h.job(nil)
	body := `{"action":"print","handoff_id":"` + testHandoff + `","ref":{"model_id":12,"file_id":34},"source":{"app":"library-app","label":"Calibration Cube","url":"http://library.example:3000/models/12"},"tags":["a","b"],"revision_label":"r1","revision_notes":"notes","revision_status":"needs_test"}`
	first := h.send(j, body)
	if first.Code != 202 {
		t.Fatal(first.Code, first.Body)
	}
	answer := checkSchema(t, destinationSchema, first.Body.Bytes())
	sum := sha256.Sum256([]byte("G28\n"))
	id := submissionID("library", testHandoff, hex.EncodeToString(sum[:]))
	if answer["submission_id"] != id || answer["duplicate"] != false || answer["open_url"] != "http://library.example:3000/ingest/job-1?then=print" {
		t.Fatal(first.Body)
	}
	golden(t, "destination-send.v1.response", first.Body.Bytes())
	got := receiver.got[0]
	golden(t, "orca-native-context.v2.sent", []byte(got.fields["native_context"]))
	delete(got.fields, "native_context")
	want := map[string]string{"submission_id": id, "model_name": "Calibration Cube", "collection": "Inbox", "tags": "a,b", "revision_label": "r1", "revision_notes": "notes", "revision_status": "needs_test"}
	if !reflect.DeepEqual(got.fields, want) || got.filename != "Cube.gcode" || got.file != "G28\n" || got.auth != "Bearer "+testToken {
		t.Fatalf("%+v", got)
	}

	again := h.send(j, strings.Replace(body, `"print"`, `"save"`, 1))
	if repeat := checkSchema(t, destinationSchema, again.Body.Bytes()); repeat["submission_id"] != id || repeat["duplicate"] != true {
		t.Fatal(again.Body)
	}

	alias := h.request("POST", "/api/v1/slices/"+j.ID+"/send-to/library", `{"action":"save","collection":"Mine","model_name":"Named","filename":"other.gcode"}`)
	if alias.Code != 202 {
		t.Fatal(alias.Code, alias.Body)
	}
	if got = receiver.got[2]; got.fields["collection"] != "Mine" || got.fields["model_name"] != "Named" || got.filename != "other.gcode" || got.context["ref"] != nil {
		t.Fatalf("%+v", got)
	}
}

func TestSendContextWithoutStatisticsOrInputs(t *testing.T) {
	t.Setenv("ORCA_BUILD_REVISION", "0123456789abcdef")
	receiver := newReceiver(t)
	h := newDestinationHarness(t, libraryDestination(receiver.URL))
	j := h.job(func(j *Job) { j.slice, j.Request = nil, JobRequest{Output: "gcode.3mf"} })
	if w := h.send(j, `{"action":"save"}`); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	got := receiver.got[0]
	golden(t, "orca-native-context.v2.sent-minimal", []byte(got.fields["native_context"]))
	if got.context["classification"] != "unknown" || len(got.context["filaments"].([]any)) != 0 || got.filename != "plate_1.gcode.3mf" || got.fields["model_name"] != "plate_1" {
		t.Fatalf("%+v", got)
	}
	if _, ok := got.fields["collection"]; ok {
		t.Fatal("collection sent without a value")
	}
	for name, value := range got.context["print_stats"].(map[string]any) {
		if value != nil {
			t.Error(name, value)
		}
	}

	j.Request.Files = []string{"a.stl", "b.stl"}
	if err := os.WriteFile(j.OutputPath("gcode.3mf"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	label := strings.Repeat("é", 200)
	if w := h.send(j, `{"action":"save","source":{"app":"library-app","label":"`+label+`"}}`); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	if got = receiver.got[1]; got.context["classification"] != "multi_object" || got.fields["model_name"] != label {
		t.Fatalf("%+v", got)
	}
}

func TestSendRefusals(t *testing.T) {
	receiver := newReceiver(t)
	h := newDestinationHarness(t, libraryDestination(receiver.URL))
	j := h.job(nil)
	for _, body := range []string{``, `[]`, `{}`, `{"action":"slice"}`, `{"action":"save","extra":1}`, `{"Action":"save"}`,
		`{"action":"save","handoff_id":"abc"}`, `{"action":"save","ref":{"a":{}}}`, `{"action":"save","ref":null}`, `{"action":"save","ref":{"a":1.5}}`,
		`{"action":"save","source":{"label":"x"}}`, `{"action":"save","source":{"app":"library-app","url":"javascript:1"}}`,
		`{"action":"save","filename":"a/b.gcode"}`, `{"action":"save","filename":"b.gcode.3mf"}`, `{"action":"save","model_name":""}`,
		`{"action":"save","tags":["a,b"]}`, `{"action":"save","revision_status":"good"}`} {
		wantFailure(t, h.send(j, body), 400, "destination_request_invalid")
	}
	wantFailure(t, h.request("POST", "/api/jobs/"+j.ID+"/send-to/other", `{"action":"save"}`), 404, "destination_not_configured")
	wantFailure(t, h.request("POST", "/api/jobs/missing/send-to/library", `{"action":"save"}`), 404, "couldnt_find_slice_job")
	problem := wantFailure(t, h.request("POST", "/api/v1/slices/"+j.ID+"/send-to/other", `{"action":"save"}`), 404, "not_found")
	if problem["original_code"] != "destination_not_configured" || problem["type"] != "about:blank" {
		t.Fatal(problem)
	}
	problem = wantFailure(t, h.request("POST", "/api/v1/slices/"+j.ID+"/send-to/library", `{}`), 400, "invalid_request")
	if problem["original_code"] != "destination_request_invalid" || problem["reason"] != "destination_request_invalid" {
		t.Fatal(problem)
	}
	wantFailure(t, h.request("POST", "/api/jobs/"+j.ID+"/send-to/library", `{"action":"save"}`, "Sec-Fetch-Site", "cross-site"), 403, "cross_site_request")

	j.state = StateRunning
	wantFailure(t, h.send(j, `{"action":"save"}`), 409, "job_doesnt_have_finished")
	j.state = StateDone
	for _, change := range []func(){func() { j.Request.Output = "3mf" }, func() { j.Request.MeshOp = "repair" }} {
		saved := j.Request
		change()
		wantFailure(t, h.send(j, `{"action":"save"}`), 409, "destination_output_unsupported")
		j.Request = saved
	}
	if err := os.Remove(j.OutputPath("gcode")); err != nil {
		t.Fatal(err)
	}
	wantFailure(t, h.send(j, `{"action":"save"}`), 410, "job_output_expired")
	problem = wantFailure(t, h.request("POST", "/api/v1/slices/"+j.ID+"/send-to/library", `{"action":"save"}`), 410, "expired")
	if problem["original_code"] != "job_output_expired" {
		t.Fatal(problem)
	}
	if len(receiver.got) != 0 {
		t.Fatal("refused sends reached the destination")
	}
}

func TestSendErrorMapping(t *testing.T) {
	var elsewhere int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere++ }))
	defer other.Close()
	reply := func(status int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	cases := []struct {
		status int
		body   string
		code   string
		detail any
	}{
		{401, `{"detail":"not_authenticated"}`, "destination_auth_failed", "not_authenticated"},
		{401, `{"detail":"invalid_api_key"}`, "destination_auth_failed", "invalid_api_key"},
		{403, `{"detail":"insufficient_scope"}`, "destination_auth_failed", "insufficient_scope"},
		{403, `{"detail":"api_key_permission_denied"}`, "destination_rejected", "api_key_permission_denied"},
		{403, `{"detail":"collection_required"}`, "destination_rejected", "collection_required"},
		{403, `{"detail":"collection_permission_denied"}`, "destination_rejected", "collection_permission_denied"},
		{422, `{"detail":[{"msg":"bad"}]}`, "destination_rejected", nil},
		{500, `host library.internal:8000 broke`, "destination_rejected", nil},
		{400, `{"detail":"` + testToken + `"}`, "destination_rejected", nil},
		{202, `{"job_id":"../x"}`, "destination_rejected", nil},
		{202, `{}`, "destination_rejected", nil},
	}
	receiver := newReceiver(t)
	h := newDestinationHarness(t, libraryDestination(receiver.URL))
	j := h.job(nil)
	for _, c := range cases {
		receiver.got = nil
		receiver.answer = reply(c.status, c.body)
		body := wantFailure(t, h.send(j, `{"action":"save"}`), 502, c.code)
		if body["upstream_code"] != c.detail || body["upstream_status"] != float64(c.status) || len(receiver.got) != 1 {
			t.Errorf("%s: %v after %d requests", c.body, body, len(receiver.got))
		}
	}
	receiver.answer = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}
	wantFailure(t, h.send(j, `{"action":"save"}`), 502, "destination_rejected")
	if elsewhere != 0 {
		t.Fatal("redirect followed")
	}

	release := make(chan struct{})
	receiver.answer = func(w http.ResponseWriter, r *http.Request) { <-release }
	slow := libraryDestination(receiver.URL)
	slow.Timeout = 100 * time.Millisecond
	timed := newDestinationHarness(t, slow)
	wantFailure(t, timed.send(timed.job(nil), `{"action":"save"}`), 504, "destination_timeout")
	close(release)

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	down := newDestinationHarness(t, libraryDestination(closed.URL))
	w := down.send(down.job(nil), `{"action":"save"}`)
	wantFailure(t, w, 502, "destination_unreachable")
	if strings.Contains(w.Body.String(), "127.0.0.1") {
		t.Fatal(w.Body)
	}
}

func TestDestinationScopes(t *testing.T) {
	for path, want := range map[string]string{"/api/jobs/x/send-to/library": "print", "/api/v1/slices/x/send-to/library": "print"} {
		canonical, _ := apiPath(path)
		if got := routeScope(httptest.NewRequest("POST", canonical, nil)); got != want {
			t.Errorf("%s: %s", path, got)
		}
	}
	if got := routeScope(httptest.NewRequest("GET", "/api/destinations", nil)); got != "read" {
		t.Error(got)
	}
	receiver := newReceiver(t)
	h := newDestinationHarness(t, libraryDestination(receiver.URL))
	j := h.job(nil)
	tokens, err := newTokenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{tokens: tokens, jobs: h.jobs, cfg: Config{Destinations: []destination{libraryDestination(receiver.URL)}}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/jobs/{id}/send-to/{destination}", server.sendToDestination)
	h.handler = server.middleware(mux)
	_, admin, err := tokens.create(nil, "admin", []string{"admin"}, false)
	if err != nil {
		t.Fatal(err)
	}
	actor := tokens.bySecret(admin)
	secret := map[string]string{"admin": admin}
	for _, scope := range []string{"read", "slice", "print"} {
		if _, secret[scope], err = tokens.create(actor, scope, []string{scope}, false); err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/jobs/" + j.ID + "/send-to/library"
	wantFailure(t, h.request("POST", path, `{"action":"save"}`), 401, "access_token_required")
	problem := wantFailure(t, h.request("POST", "/api/v1/slices/"+j.ID+"/send-to/library", `{"action":"save"}`), 401, "unauthorized")
	if problem["original_code"] != "access_token_required" {
		t.Fatal(problem)
	}
	for _, scope := range []string{"read", "slice"} {
		wantFailure(t, h.request("POST", path, `{"action":"save"}`, "Authorization", "Bearer "+secret[scope]), 403, "scope_required")
	}
	if w := h.request("POST", path, `{"action":"save"}`, "Authorization", "Bearer "+secret["print"]); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
}

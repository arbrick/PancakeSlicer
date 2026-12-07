package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OrcaSlicer/OrcaSlicer/server/resolve"
)

const testSTL = "solid a\n facet normal 0 0 1\n  outer loop\n   vertex 0 0 0\n   vertex 1 0 0\n   vertex 0 1 0\n  endloop\n endfacet\nendsolid a\n"
const testOBJ = "v 0 0 0\nv 1 0 0\nv 0 1 0\nf 1 2 3\n"
const testSTEP = "ISO-10303-21;\nHEADER;\nENDSEC;\n"
const testAMF = `<?xml version="1.0"?><amf unit="millimeter"></amf>`
const testMeta = `{"version":1,"source":{"app":"library-app","label":"Bracket"},"ref":{"model_id":7,"file_id":9},"return":{"destination":"library"}}`

type handoffHarness struct {
	t       *testing.T
	cfg     Config
	handler http.Handler
}

func newHandoffHarness(t *testing.T, edit ...func(*Config)) *handoffHarness {
	t.Helper()
	cfg := Config{DataDir: t.TempDir(), Listen: "0.0.0.0:8780", Options: &cachedResponse{plain: []byte("{}")},
		MaxUploadSize: 32 << 20, UploadMinRate: 1, Handoffs: true, PublicURL: "http://pancake.example:6868/",
		HandoffTTL: time.Hour, MaxHandoffs: 64, HandoffMaxBytes: 64 << 20}
	for _, change := range edit {
		change(&cfg)
	}
	h := &handoffHarness{t: t, cfg: cfg}
	h.restart()
	return h
}

func (h *handoffHarness) restart() {
	jobs := &JobManager{cfg: h.cfg, stop: make(chan struct{})}
	h.t.Cleanup(func() { close(jobs.stop) })
	h.handler = NewServer(h.cfg, jobs, &resolve.Catalog{})
}

func (h *handoffHarness) do(method, target string, body io.Reader, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, body)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	return w
}

type part struct{ name, filename, data string }

func multipartBody(parts ...part) (io.Reader, string) {
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	for _, p := range parts {
		header := textproto.MIMEHeader{}
		disposition := `form-data; name="` + p.name + `"`
		if p.filename != "" {
			disposition += `; filename=` + strconv.Quote(p.filename)
		}
		header.Set("Content-Disposition", disposition)
		w, _ := m.CreatePart(header)
		io.WriteString(w, p.data)
	}
	m.Close()
	return &b, m.FormDataContentType()
}

func (h *handoffHarness) post(target string, parts []part, headers ...string) *httptest.ResponseRecorder {
	body, contentType := multipartBody(parts...)
	return h.do("POST", target, body, append([]string{"Content-Type", contentType}, headers...)...)
}

func (h *handoffHarness) create(meta string, files ...part) *httptest.ResponseRecorder {
	return h.post("/api/v1/handoffs", append([]part{{name: "meta", data: meta}}, files...))
}

func stlPart(name string) part { return part{"file", name, testSTL} }

func zipOf(t *testing.T, entries ...[2]string) string {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, e := range entries {
		w, err := z.Create(e[0])
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, e[1])
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func record(t *testing.T, w *httptest.ResponseRecorder, status int) HandoffRecord {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	if err := validateHandoffRecord(w.Body.Bytes()); err != nil {
		t.Fatalf("response breaks the record schema: %v: %s", err, w.Body)
	}
	var r HandoffRecord
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func refused(t *testing.T, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	var body map[string]any
	json.Unmarshal(w.Body.Bytes(), &body)
	got := body["code"]
	if original, ok := body["original_code"]; ok {
		got = original
	}
	if w.Code != status || got != code {
		t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, status, code)
	}
	return body
}

func fixClock(t *testing.T, at time.Time) *time.Time {
	t.Helper()
	now := at
	old := handoffNow
	handoffNow = func() time.Time { return now }
	t.Cleanup(func() { handoffNow = old })
	return &now
}

func golden(t *testing.T, label string, body []byte) {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, bytes.TrimSpace(body), "", "  "); err != nil {
		t.Fatal(err)
	}
	out.WriteByte('\n')
	if err := os.MkdirAll("testdata/contract-out", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("testdata/contract-out/handoff-record.v1."+label+".json", out.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
}

func (h *handoffHarness) assetExists(key string) bool {
	_, err := os.Stat((&workspaceStore{root: filepath.Join(h.cfg.DataDir, "workspace")}).assetPath(key))
	return err == nil
}

func (h *handoffHarness) assetCount() int {
	entries, _ := os.ReadDir(filepath.Join(h.cfg.DataDir, "workspace", "assets"))
	return len(entries)
}

func TestHandoffLifecycle(t *testing.T) {
	now := fixClock(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	oldID := handoffNewID
	handoffNewID = func() (string, error) { return "0123456789abcdef0123456789abcdef", nil }
	t.Cleanup(func() { handoffNewID = oldID })
	h := newHandoffHarness(t)

	w := h.create(testMeta, stlPart("Bracket.STL"))
	created := record(t, w, 201)
	golden(t, "created", w.Body.Bytes())
	if w.Header().Get("Location") != "/api/v1/handoffs/"+created.ID {
		t.Fatalf("Location %q", w.Header().Get("Location"))
	}
	if created.State != "pending" || created.OpenURL != "http://pancake.example:6868/?handoff="+created.ID ||
		created.Expires.Sub(created.Created) != time.Hour || created.Files[0].Name != "Bracket.stl" || created.Files[0].Bytes != int64(len(testSTL)) {
		t.Fatalf("record %+v", created)
	}
	var meta bytes.Buffer
	json.Compact(&meta, created.Meta.RawMessage)
	if meta.String() != testMeta {
		t.Fatalf("meta %s", meta.String())
	}
	if got := h.do("GET", "/api/assets/"+created.Files[0].Key, nil); got.Code != 200 || got.Body.String() != testSTL {
		t.Fatalf("asset %d", got.Code)
	}
	if entries, _ := os.ReadDir(filepath.Join(h.cfg.DataDir, "handoffs", "pending")); len(entries) != 0 {
		t.Fatalf("marker left behind: %v", entries)
	}
	record(t, h.do("GET", "/api/handoffs/"+created.ID, nil), 200)

	*now = now.Add(time.Minute)
	w = h.do("POST", "/api/v1/handoffs/"+created.ID+"/opened", nil)
	first := record(t, w, 200)
	golden(t, "opened", w.Body.Bytes())
	*now = now.Add(time.Hour)
	second := record(t, h.do("POST", "/api/handoffs/"+created.ID+"/opened", nil), 200)
	if first.State != "opened" || !second.Opened.Equal(*first.Opened) {
		t.Fatalf("opened is not idempotent: %v %v", first.Opened, second.Opened)
	}

	*now = first.Opened.Add(handoffRetention - time.Second)
	record(t, h.do("GET", "/api/v1/handoffs/"+created.ID, nil), 200)
	*now = first.Opened.Add(handoffRetention)
	refused(t, h.do("GET", "/api/v1/handoffs/"+created.ID, nil), 404, "handoff_not_found")
}

func TestHandoffZipAndNames(t *testing.T) {
	fixClock(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	oldID := handoffNewID
	handoffNewID = func() (string, error) { return "fedcba9876543210fedcba9876543210", nil }
	t.Cleanup(func() { handoffNewID = oldID })
	h := newHandoffHarness(t)
	threeMF := zipOf(t, [2]string{"[Content_Types].xml", "<Types/>"}, [2]string{"3D/3dmodel.model", "<model></model>"})
	archive := zipOf(t, [2]string{"a/Part.STL", testSTL}, [2]string{"b/part.stl", testSTL + "\n"}, [2]string{"c.obj", testOBJ},
		[2]string{"d.stp", testSTEP}, [2]string{"e.amf", testAMF}, [2]string{"plate.3mf", threeMF},
		[2]string{"bad\x01name.step", testSTEP}, [2]string{"readme.txt", "hi"}, [2]string{"__MACOSX/._c.obj", "junk"})
	w := h.create(testMeta, part{"file[]", "set.zip", archive}, part{"file", "project.3mf", threeMF})
	got := record(t, w, 201)
	golden(t, "zip", w.Body.Bytes())
	names := []string{}
	for _, f := range got.Files {
		names = append(names, f.Name)
	}
	slices.Sort(names)
	want := []string{"Part.stl", "badname.step", "c.obj", "d.stp", "e.amf", "part-2.stl", "plate.3mf", "project.3mf"}
	if !slices.Equal(names, want) {
		t.Fatalf("names %v", names)
	}
}

func TestHandoffMetaAsFilePart(t *testing.T) {
	h := newHandoffHarness(t)
	record(t, h.post("/api/handoffs", []part{{"meta", "meta.json", testMeta}, stlPart("a.stl")}), 201)
}

func TestHandoffRequestRefusals(t *testing.T) {
	h := newHandoffHarness(t, func(c *Config) { c.MaxUploadSize = 64 << 10 })
	many := []part{}
	for i := range 65 {
		many = append(many, stlPart(strconv.Itoa(i)+".stl"))
	}
	meta := part{name: "meta", data: testMeta}
	for _, tc := range []struct {
		name   string
		parts  []part
		status int
		code   string
	}{
		{"no meta", []part{stlPart("a.stl")}, 400, "handoff_meta_missing"},
		{"meta not JSON", []part{{name: "meta", data: "{"}, stlPart("a.stl")}, 400, "handoff_meta_invalid"},
		{"meta with trailing data", []part{{name: "meta", data: testMeta + "{}"}, stlPart("a.stl")}, 400, "handoff_meta_invalid"},
		{"no files", []part{meta}, 400, "handoff_files_missing"},
		{"extension", []part{meta, {"file", "a.gcode", "G1"}}, 400, "handoff_file_unsupported"},
		{"too many", append([]part{meta}, many...), 400, "handoff_too_many_files"},
		{"too large", []part{meta, {"file", "a.stl", strings.Repeat("x", 128<<10)}}, 413, "handoff_too_large"},
		{"not a model", []part{meta, {"file", "a.stl", "<html></html>"}}, 422, "handoff_no_models"},
		{"zip without models", []part{meta, {"file", "a.zip", zipOf(t, [2]string{"a.txt", "hi"})}}, 422, "handoff_no_models"},
		{"broken zip", []part{meta, {"file", "a.zip", "PK\x03\x04nope"}}, 422, "handoff_no_models"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := h.post("/api/handoffs", tc.parts)
			if body := refused(t, legacy, tc.status, tc.code); body["original_code"] != nil {
				t.Fatalf("legacy envelope changed: %v", body)
			}
			body := refused(t, h.post("/api/v1/handoffs", tc.parts), tc.status, tc.code)
			if body["original_code"] != tc.code {
				t.Fatalf("original_code %v", body)
			}
			if tc.status == 400 && (body["code"] != "invalid_request" || body["reason"] != tc.code) {
				t.Fatalf("v1 400 %v", body)
			}
		})
	}
	if h.assetCount() != 0 {
		t.Fatal("a refused handoff stored assets")
	}
}

func TestHandoffArchiveSafety(t *testing.T) {
	h := newHandoffHarness(t)
	symlink := func() string {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		header := &zip.FileHeader{Name: "link.stl"}
		header.SetMode(fs.ModeSymlink | 0777)
		w, _ := z.CreateHeader(header)
		io.WriteString(w, "/etc/passwd")
		z.Close()
		return b.String()
	}()
	manyModels, manyEntries := [][2]string{}, [][2]string{{"a.stl", testSTL}}
	for i := range 129 {
		manyModels = append(manyModels, [2]string{strconv.Itoa(i) + ".stl", testSTL})
	}
	for i := range 4096 {
		manyEntries = append(manyEntries, [2]string{strconv.Itoa(i) + ".txt", ""})
	}
	bomb := func() string {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.CreateRaw(&zip.FileHeader{Name: "big.stl", Method: zip.Deflate, CompressedSize64: 2, UncompressedSize64: uint64(urlImportLimit) + 1})
		w.Write([]byte{3, 0})
		z.Close()
		return b.String()
	}()
	inner := zipOf(t, [2]string{"a.stl", testSTL})
	for name, archive := range map[string]string{
		"nested zip":           zipOf(t, [2]string{"a.stl", testSTL}, [2]string{"more.zip", inner}),
		"disguised nested zip": zipOf(t, [2]string{"a.3mf", inner}),
		"symlink":              symlink,
		"absolute":             zipOf(t, [2]string{"/a.stl", testSTL}),
		"drive letter":         zipOf(t, [2]string{`C:\a.stl`, testSTL}),
		"dot dot":              zipOf(t, [2]string{"x/../../a.stl", testSTL}),
		"backslash dot dot":    zipOf(t, [2]string{`..\a.stl`, testSTL}),
		"too many models":      zipOf(t, manyModels...),
		"too many entries":     zipOf(t, manyEntries...),
		"expanded too large":   bomb,
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, h.create(testMeta, part{"file", "a.zip", archive}), 422, "handoff_archive_unsafe")
		})
	}
	t.Run("65 to 128 models", func(t *testing.T) {
		refused(t, h.create(testMeta, part{"file", "a.zip", zipOf(t, manyModels[:65]...)}), 400, "handoff_too_many_files")
	})
	if h.assetCount() != 0 {
		t.Fatal("a refused archive stored assets")
	}
}

func TestURLImportStillSkipsNestedZips(t *testing.T) {
	s := &Server{workspace: &workspaceStore{root: t.TempDir()}}
	files, err := s.urlImportAssets(context.Background(), []byte(zipOf(t, [2]string{"a.stl", testSTL}, [2]string{"b.zip", "x"})), "set.zip")
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
}

func TestHandoffExpiry(t *testing.T) {
	now := fixClock(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	h := newHandoffHarness(t)
	r := record(t, h.create(`{"version":1,"source":{"app":"library-app"},"expires_in":60}`, stlPart("a.stl")), 201)
	if r.Expires.Sub(r.Created) != time.Minute {
		t.Fatal(r.Expires)
	}
	*now = r.Expires
	body := refused(t, h.do("GET", "/api/v1/handoffs/"+r.ID, nil), 410, "handoff_expired")
	if body["code"] != "expired" {
		t.Fatal(body)
	}
	refused(t, h.do("GET", "/api/handoffs/"+r.ID, nil), 410, "handoff_expired")
	refused(t, h.do("POST", "/api/handoffs/"+r.ID+"/opened", nil), 410, "handoff_expired")
	*now = r.Expires.Add(handoffRetention)
	refused(t, h.do("GET", "/api/handoffs/"+r.ID, nil), 404, "handoff_not_found")
	refused(t, h.do("GET", "/api/handoffs/nope", nil), 404, "handoff_not_found")
}

func TestHandoffDeleteAndSweep(t *testing.T) {
	now := fixClock(t, time.Now())
	h := newHandoffHarness(t)
	preexisting := part{"file", "old.obj", testOBJ}
	pre := record(t, h.create(testMeta, preexisting), 201)
	if err := os.Remove(filepath.Join(h.cfg.DataDir, "handoffs", pre.ID+".json")); err != nil {
		t.Fatal(err)
	}
	a := record(t, h.create(testMeta, stlPart("a.stl"), preexisting, part{"file", "kept.step", testSTEP}), 201)
	b := record(t, h.create(testMeta, stlPart("b.stl")), 201)
	shared, old, referenced := a.Files[0].Key, a.Files[1].Key, a.Files[2].Key
	draft := `{"operationId":"op-1","sequence":1,"document":{"doc":{"files":{"` + referenced + `":"kept.step"}}}}`
	if w := h.do("PUT", "/api/drafts/d1", strings.NewReader(draft)); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}

	if w := h.do("DELETE", "/api/v1/handoffs/"+a.ID, nil); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	if !h.assetExists(shared) || !h.assetExists(old) || !h.assetExists(referenced) {
		t.Fatal("deleted an asset that is shared, pre-existing or referenced")
	}
	refused(t, h.do("DELETE", "/api/handoffs/"+a.ID, nil), 404, "handoff_not_found")
	if w := h.do("DELETE", "/api/handoffs/"+b.ID, nil); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	if h.assetExists(shared) || !h.assetExists(old) {
		t.Fatal("the last owner must remove the shared asset and nothing pre-existing")
	}

	c := record(t, h.create(testMeta, stlPart("c.stl")), 201)
	*now = c.Expires.Add(handoffRetention - time.Second)
	h.restart()
	if !h.assetExists(c.Files[0].Key) {
		t.Fatal("swept inside retention")
	}
	*now = c.Expires.Add(handoffRetention)
	h.restart()
	if h.assetExists(c.Files[0].Key) {
		t.Fatal("startup sweep kept an expired handoff's asset")
	}
	if ids, _ := handoffIDs(filepath.Join(h.cfg.DataDir, "handoffs")); len(ids) != 0 {
		t.Fatal(ids)
	}
}

func TestHandoffSweepAbandonedCreate(t *testing.T) {
	h := newHandoffHarness(t)
	r := record(t, h.create(testMeta, stlPart("a.stl")), 201)
	key := r.Files[0].Key
	dir := filepath.Join(h.cfg.DataDir, "handoffs")
	if err := os.Remove(filepath.Join(dir, r.ID+".json")); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "pending", r.ID+".json")
	if err := writeHandoffJSON(marker, handoffMarker{Assets: []string{key}}); err != nil {
		t.Fatal(err)
	}
	h.restart()
	if !h.assetExists(key) {
		t.Fatal("a fresh marker's assets were removed")
	}
	old := time.Now().Add(-handoffMarkerAge - time.Minute)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	h.restart()
	if _, err := os.Stat(marker); h.assetExists(key) || err == nil {
		t.Fatal("abandoned create was not cleaned up")
	}
}

func TestHandoffCorruptRecordIsSkipped(t *testing.T) {
	now := fixClock(t, time.Now())
	h := newHandoffHarness(t)
	a := record(t, h.create(testMeta, stlPart("a.stl")), 201)
	bad := filepath.Join(h.cfg.DataDir, "handoffs", strings.Repeat("b", 32)+".json")
	if err := os.WriteFile(bad, []byte(`{"files":[{"key":"`+a.Files[0].Key+`"`), 0600); err != nil {
		t.Fatal(err)
	}
	b := record(t, h.create(testMeta, part{"file", "b.obj", testOBJ}), 201)
	*now = b.Expires.Add(handoffRetention)
	h.restart()
	if !h.assetExists(a.Files[0].Key) || h.assetExists(b.Files[0].Key) {
		t.Fatal("sweep must run past a corrupt record and keep the assets it names")
	}
	if _, err := os.Stat(bad); err != nil {
		t.Fatal(err)
	}
}

func TestHandoffQuotas(t *testing.T) {
	now := fixClock(t, time.Now())
	h := newHandoffHarness(t, func(c *Config) { c.MaxHandoffs = 2 })
	record(t, h.create(testMeta, stlPart("a.stl")), 201)
	r := record(t, h.create(testMeta, stlPart("a.stl")), 201)
	refused(t, h.create(testMeta, stlPart("a.stl")), 429, "handoff_limit_reached")
	*now = r.Expires
	record(t, h.create(testMeta, stlPart("a.stl")), 201)

	h = newHandoffHarness(t, func(c *Config) { c.HandoffMaxBytes = int64(len(testSTL)) })
	record(t, h.create(testMeta, stlPart("a.stl")), 201)
	record(t, h.create(testMeta, stlPart("again.stl")), 201)
	refused(t, h.create(testMeta, part{"file", "b.obj", testOBJ}), 429, "handoff_quota_exceeded")
	if h.assetCount() != 1 {
		t.Fatal("a refused handoff stored assets")
	}
}

func TestHandoffStorageFailure(t *testing.T) {
	h := newHandoffHarness(t)
	if err := os.MkdirAll(filepath.Join(h.cfg.DataDir, "workspace"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.cfg.DataDir, "workspace", "assets"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	refused(t, h.create(testMeta, stlPart("a.stl")), 503, "handoff_storage_unavailable")
	var refusal *handoffError
	if err := handoffStorageError(&fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}); !errors.As(err, &refusal) || refusal.status != 507 {
		t.Fatal(err)
	}
}

func TestHandoffAccess(t *testing.T) {
	h := newHandoffHarness(t, func(c *Config) { c.BearerToken = "admin-secret" })
	token := func(scope string) string {
		w := h.do("POST", "/api/tokens", strings.NewReader(`{"name":"`+scope+`","scopes":["`+scope+`"]}`), "Authorization", "Bearer admin-secret")
		var out struct {
			Secret string `json:"token"`
		}
		if json.Unmarshal(w.Body.Bytes(), &out); w.Code != 201 || out.Secret == "" {
			t.Fatal(w.Code, w.Body)
		}
		return "Bearer " + out.Secret
	}
	read, slice, print := token("read"), token("slice"), token("print")
	parts := []part{{name: "meta", data: testMeta}, stlPart("a.stl")}
	refused(t, h.post("/api/v1/handoffs", parts), 401, "access_token_required")
	body := refused(t, h.post("/api/v1/handoffs", parts, "Authorization", read), 403, "scope_required")
	if body["code"] != "forbidden" {
		t.Fatal(body)
	}
	refused(t, h.post("/api/handoffs", parts, "Authorization", print), 403, "scope_required")
	r := record(t, h.post("/api/v1/handoffs", parts, "Authorization", slice), 201)
	record(t, h.do("GET", "/api/handoffs/"+r.ID, nil, "Authorization", read), 200)
	refused(t, h.do("POST", "/api/handoffs/"+r.ID+"/opened", nil, "Authorization", read), 403, "scope_required")
	refused(t, h.do("DELETE", "/api/handoffs/"+r.ID, nil, "Authorization", read), 403, "scope_required")
	record(t, h.do("POST", "/api/handoffs/"+r.ID+"/opened", nil, "Authorization", slice), 200)
	if w := h.do("DELETE", "/api/handoffs/"+r.ID, nil, "Authorization", slice); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestHandoffCrossSite(t *testing.T) {
	h := newHandoffHarness(t)
	parts := []part{{name: "meta", data: testMeta}, stlPart("a.stl")}
	refused(t, h.post("/api/v1/handoffs", parts, "Sec-Fetch-Site", "cross-site"), 403, "cross_site_request")
	refused(t, h.post("/api/handoffs", parts, "Sec-Fetch-Site", "cross-site"), 403, "cross_site_request")
}

func TestHandoffRouteScope(t *testing.T) {
	for _, tc := range []struct{ method, path, scope string }{
		{"POST", "/api/handoffs", "slice"},
		{"GET", "/api/handoffs/abc", "read"},
		{"DELETE", "/api/handoffs/abc", "slice"},
		{"POST", "/api/handoffs/abc/opened", "slice"},
		{"POST", "/api/handoffs/abc/other", "admin"},
		{"POST", "/api/handoffs/abc/opened/more", "admin"},
		{"POST", "/api/handoffs/", "admin"},
		{"POST", "/api/handoffsx", "admin"},
	} {
		if got := routeScope(httptest.NewRequest(tc.method, tc.path, nil)); got != tc.scope {
			t.Errorf("%s %s: %q, want %q", tc.method, tc.path, got, tc.scope)
		}
	}
}

func TestHandoffsOff(t *testing.T) {
	h := newHandoffHarness(t, func(c *Config) { c.Handoffs, c.PublicURL = false, "" })
	id := strings.Repeat("a", 32)
	for _, prefix := range []string{"/api", "/api/v1"} {
		stock := h.do("GET", prefix+"/no-such-route", nil)
		for _, route := range [][2]string{{"POST", "/handoffs"}, {"GET", "/handoffs/" + id}, {"DELETE", "/handoffs/" + id}, {"POST", "/handoffs/" + id + "/opened"}} {
			got := h.do(route[0], prefix+route[1], nil)
			if got.Code != 404 || got.Body.String() != stock.Body.String() {
				t.Errorf("%s %s%s: %d %s", route[0], prefix, route[1], got.Code, got.Body)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(h.cfg.DataDir, "handoffs")); err == nil {
		t.Error("handoff storage created while off")
	}
	if w := h.do("GET", "/api/about", nil); !strings.Contains(w.Body.String(), `"handoffs":false`) {
		t.Error(w.Body)
	}
	if w := newHandoffHarness(t).do("GET", "/api/v1/about", nil); !strings.Contains(w.Body.String(), `"handoffs":true`) {
		t.Error(w.Body)
	}
}

func TestHandoffOpenAPI(t *testing.T) {
	h := newHandoffHarness(t, func(c *Config) { c.Handoffs = false })
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Scope       string `json:"x-scope"`
			RequestBody struct {
				Content map[string]struct {
					Encoding map[string]struct {
						ContentType string `json:"contentType"`
					} `json:"encoding"`
				} `json:"content"`
			} `json:"requestBody"`
			Responses map[string]any `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(h.do("GET", "/api/v1/openapi.json", nil).Body.Bytes(), &spec); err != nil {
		t.Fatal(err)
	}
	create := spec.Paths["/handoffs"]["post"]
	if create.OperationID != "createHandoff" || create.Scope != "slice" || create.Responses["201"] == nil ||
		create.RequestBody.Content["multipart/form-data"].Encoding["meta"].ContentType != "application/json" {
		t.Fatalf("%+v", create)
	}
	if spec.Paths["/handoffs/{id}"]["get"].Scope != "read" || spec.Paths["/handoffs/{id}"]["delete"].Responses["204"] == nil ||
		spec.Paths["/handoffs/{id}/opened"]["post"].OperationID != "markHandoffOpened" {
		t.Fatal(spec.Paths["/handoffs/{id}"])
	}
}

func TestHandoffConfig(t *testing.T) {
	parse := func(args ...string) Config {
		return parseConfig(flag.NewFlagSet("t", flag.ContinueOnError), args)
	}
	if c := parse(); c.Handoffs || c.HandoffTTL != time.Hour || c.MaxHandoffs != 64 || c.HandoffMaxBytes != 1024<<20 {
		t.Fatalf("%v %v %v %v", c.Handoffs, c.HandoffTTL, c.MaxHandoffs, c.HandoffMaxBytes)
	}
	valid := parse("-handoffs", "-public-url", "https://host.example/slicer")
	for _, bad := range []string{"", "host.example", "ftp://host.example", "HTTP://host.example", "http://", "http://host.example/?a=1"} {
		c := valid
		c.PublicURL = bad
		if validateHandoffConfig(c) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestHandoffExamples(t *testing.T) {
	rules := map[string]string{
		"handoff-meta.v1.app-slug":                   "/source/app: pattern",
		"handoff-meta.v1.bad-mode":                   "/import/mode: enum",
		"handoff-meta.v1.bad-version":                "/version: const",
		"handoff-meta.v1.destination-slug":           "/return/destination: pattern",
		"handoff-meta.v1.expiry-too-long":            "/expires_in: maximum",
		"handoff-meta.v1.label-too-long":             "/source/label: maxLength",
		"handoff-meta.v1.missing-source":             ": required",
		"handoff-meta.v1.old-origin-ref":             ": additionalProperties",
		"handoff-meta.v1.ref-bad-key":                "/ref: propertyNames",
		"handoff-meta.v1.ref-nested":                 "/ref/a: type",
		"handoff-meta.v1.ref-null":                   "/ref/a: type",
		"handoff-meta.v1.source-url-scheme":          "/source/url: pattern",
		"handoff-meta.v1.unknown-field":              ": additionalProperties",
		"handoff-record.v1.bad-id":                   "/id: pattern",
		"handoff-record.v1.bad-key":                  "/files/0/key: pattern",
		"handoff-record.v1.bad-state":                "/state: enum",
		"handoff-record.v1.expires-before-created":   "expires must be after created",
		"handoff-record.v1.key-sha-mismatch":         "file key must equal sha256-<sha256>",
		"handoff-record.v1.name-suffix":              "/files/0/name: pattern",
		"handoff-record.v1.name-with-slash":          "/files/0/name: pattern",
		"handoff-record.v1.no-files":                 "/files: minItems",
		"handoff-record.v1.old-field-names":          ": additionalProperties",
		"handoff-record.v1.opened-without-timestamp": "/opened: type",
		"handoff-record.v1.pending-with-timestamp":   "/opened: type",
		"handoff-record.v1.size-name":                "/files/0: additionalProperties",
		"handoff-record.v1.url-id-mismatch":          "open_url must end with handoff=<id>",
		"handoff-record.v1.url-scheme":               "/open_url: pattern",
	}
	h := newHandoffHarness(t)
	names, err := filepath.Glob("testdata/handoff-examples/*.json")
	if err != nil {
		t.Fatal(err)
	}
	invalid := 0
	for _, name := range names {
		base := strings.TrimSuffix(filepath.Base(name), ".json")
		t.Run(base, func(t *testing.T) {
			raw, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			label, bad := strings.CutSuffix(base, ".invalid")
			if bad {
				invalid++
			}
			validate := validateHandoffRecord
			if strings.HasPrefix(base, "handoff-meta.") {
				validate = validateHandoffMeta
			}
			err = validate(raw)
			switch {
			case !bad && err != nil:
				t.Fatal(err)
			case bad && (err == nil || err.Error() != rules[label]):
				t.Fatalf("got %v, want %q", err, rules[label])
			}
			if strings.HasPrefix(base, "handoff-meta.") {
				w := h.create(string(raw), stlPart("a.stl"))
				if bad {
					refused(t, w, 400, "handoff_meta_invalid")
				} else {
					record(t, w, 201)
				}
			}
		})
	}
	if invalid != len(rules) {
		t.Fatalf("%d invalid examples, %d rules", invalid, len(rules))
	}
}

func TestHandoffFailureTexts(t *testing.T) {
	for _, code := range []string{"handoff_not_found", "handoff_expired", "handoff_meta_missing", "handoff_meta_invalid", "handoff_files_missing",
		"handoff_file_unsupported", "handoff_too_many_files", "handoff_too_large", "handoff_no_models", "handoff_archive_unsafe",
		"handoff_limit_reached", "handoff_quota_exceeded", "handoff_storage_unavailable", "job_output_expired"} {
		if _, ok := failureTexts[code]; !ok {
			t.Error(code)
		}
	}
}

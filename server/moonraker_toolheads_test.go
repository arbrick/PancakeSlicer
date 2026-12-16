package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/OrcaSlicer/OrcaSlicer/server/resolve"
)

const moonrakerBaseObjects = `"print_stats":{"state":"standby","filename":""},"extruder":{"temperature":31.5,"target":0},"heater_bed":{"temperature":25,"target":60}`

const moonrakerTaskConfig = `"print_task_config":{
	"filament_type":["PLA","PETG","NONE","PETG"],
	"filament_vendor":["Polymaker","Generic","NONE","Generic"],
	"filament_sub_type":["PolyLite","","NONE",""],
	"filament_color_rgba":["FFFFFFFF","F8F81CFF","FFFFFFFF","8C9099FF"],
	"filament_exist":[true,true,false,true]}`

func sensorObject(tool string, enabled, detected string) string {
	return `"filament_motion_sensor e` + tool + `_filament":{"enabled":` + enabled + `,"filament_detected":` + detected + `}`
}

func moonrakerStatusFrom(t *testing.T, enabled bool, objects ...string) PrinterStatus {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/printer/objects/query" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		query := r.URL.Query()
		keys := []string{"print_task_config", "filament_motion_sensor e0_filament", "filament_motion_sensor e1_filament", "filament_motion_sensor e2_filament", "filament_motion_sensor e3_filament"}
		for _, key := range keys {
			if query.Has(key) != enabled {
				t.Errorf("query %q: has %q = %v", r.URL.RawQuery, key, query.Has(key))
			}
		}
		if strings.ContainsAny(r.URL.RawQuery, " +") {
			t.Errorf("spaces are not percent-encoded: %q", r.URL.RawQuery)
		}
		w.Write([]byte(`{"result":{"status":{` + strings.Join(append([]string{moonrakerBaseObjects}, objects...), ",") + `}}}`))
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	h := &hostSession{client: server.Client(), printer: &PrinterConfig{Kind: "moonraker"}, toolheads: enabled}
	st, err := statusHTTP(context.Background(), h, base)
	if err != nil {
		t.Fatal(err)
	}
	if st.Trays != nil {
		t.Fatalf("Trays = %+v", st.Trays)
	}
	return st
}

func TestMoonrakerToolheads(t *testing.T) {
	st := moonrakerStatusFrom(t, true, moonrakerTaskConfig, sensorObject("0", "true", "true"), sensorObject("1", "true", "false"), sensorObject("2", "true", "false"))
	want := []ToolheadFilament{
		{Type: "PLA", Vendor: "Polymaker", SubType: "PolyLite", Color: "#FFFFFF"},
		{Type: "PETG", Vendor: "Generic", Color: "#F8F81C", Unloaded: true},
		{Empty: true},
		{Type: "PETG", Vendor: "Generic", Color: "#8C9099"},
	}
	if !reflect.DeepEqual(st.Toolheads, want) {
		t.Fatalf("toolheads = %+v", st.Toolheads)
	}
}

func TestMoonrakerToolheadSensor(t *testing.T) {
	for name, tc := range map[string]struct {
		sensor   []string
		unloaded bool
	}{
		"not detected": {[]string{sensorObject("0", "true", "false")}, true},
		"detected":     {[]string{sensorObject("0", "true", "true")}, false},
		"missing":      {nil, false},
		"disabled":     {[]string{sensorObject("0", "false", "false")}, false},
		"mistyped":     {[]string{sensorObject("0", `"yes"`, `0`)}, false},
		"not object":   {[]string{`"filament_motion_sensor e0_filament":[1]`}, false},
	} {
		t.Run(name, func(t *testing.T) {
			st := moonrakerStatusFrom(t, true, append([]string{moonrakerTaskConfig}, tc.sensor...)...)
			if len(st.Toolheads) != 4 || st.Toolheads[0].Unloaded != tc.unloaded {
				t.Fatalf("toolheads = %+v", st.Toolheads)
			}
		})
	}
}

func TestMoonrakerToolheadsDoNotChangeStatus(t *testing.T) {
	before := moonrakerStatusFrom(t, false)
	for name, objects := range map[string][]string{
		"absent":             nil,
		"without type":       {`"print_task_config":{"filament_exist":[true]}`},
		"type not an array":  {`"print_task_config":{"filament_type":"PLA"}`},
		"config not object":  {`"print_task_config":7`},
		"config null":        {`"print_task_config":null`},
		"with toolheads":     {moonrakerTaskConfig},
		"disabled by config": {moonrakerTaskConfig},
	} {
		t.Run(name, func(t *testing.T) {
			st := moonrakerStatusFrom(t, name != "disabled by config", objects...)
			if (st.Toolheads != nil) != (name == "with toolheads") {
				t.Fatalf("toolheads = %+v", st.Toolheads)
			}
			st.Toolheads = nil
			if !reflect.DeepEqual(st, before) {
				t.Fatalf("status = %+v, want %+v", st, before)
			}
		})
	}
}

func TestMoonrakerToolheadArrays(t *testing.T) {
	short := moonrakerStatusFrom(t, true, `"print_task_config":{"filament_type":["PLA",3,"PETG"],"filament_vendor":["Acme"],"filament_sub_type":{},"filament_color_rgba":["nope",null],"filament_exist":["yes",true]}`, sensorObject("0", "true", "false"))
	want := []ToolheadFilament{{Type: "PLA", Vendor: "Acme"}, {}, {Type: "PETG"}}
	if !reflect.DeepEqual(short.Toolheads, want) {
		t.Fatalf("toolheads = %+v", short.Toolheads)
	}
	many := make([]string, 100)
	for i := range many {
		many[i] = "PLA"
	}
	raw, _ := json.Marshal(many)
	if st := moonrakerStatusFrom(t, true, `"print_task_config":{"filament_type":`+string(raw)+`}`); len(st.Toolheads) != maxToolheads {
		t.Fatalf("%d toolheads", len(st.Toolheads))
	}
}

func writeLibraryForToolheadTest(t *testing.T, s *Server) {
	t.Helper()
	path := filepath.Join(s.library.dir, libraryFile)
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	s.library.parsedSize, s.library.parsedTime = info.Size(), info.ModTime()
}

func TestMoonrakerToolheadSlotReports(t *testing.T) {
	dir := t.TempDir()
	s := &Server{sends: NewSendManager(nil), filamentSlots: newFilamentSlotStore(dir), library: &libraryStore{dir: dir, catalog: &resolve.Catalog{}}}
	s.library.parsed = &resolve.Library{}
	lib := s.library.parsed
	st := moonrakerStatusFrom(t, true, moonrakerTaskConfig, sensorObject("1", "true", "false"))
	s.sends.hub.status["u"] = st
	read := func() printerSlots {
		t.Helper()
		out, err := s.printerSlotsFor("u", lib)
		if err != nil {
			t.Fatal(err)
		}
		return *out
	}
	read()
	mux := http.NewServeMux()
	s.printerSlotRoutes(mux)
	get := func() map[string]any {
		t.Helper()
		writeLibraryForToolheadTest(t, s)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/printer-slots/u", nil))
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	var want []any
	if err := json.Unmarshal([]byte(`[
		{"slot":"tool0","label":"Toolhead 1","tray":{"type":"PLA","colour":"#FFFFFF","name":"Polymaker PolyLite PLA","filament_id":""},"remaining":null,"spool":null},
		{"slot":"tool1","label":"Toolhead 2","tray":{"type":"PETG","colour":"#F8F81C","name":"Generic PETG","filament_id":""},"remaining":null,"spool":null,"unloaded":true},
		{"slot":"tool2","label":"Toolhead 3","tray":{"type":"","colour":"","name":"","filament_id":""},"remaining":null,"spool":null},
		{"slot":"tool3","label":"Toolhead 4","tray":{"type":"PETG","colour":"#8C9099","name":"Generic PETG","filament_id":""},"remaining":null,"spool":null}]`), &want); err != nil {
		t.Fatal(err)
	}
	if out := get(); out["online"] != true || !reflect.DeepEqual(out["slots"], want) {
		t.Fatalf("online report = %+v", out)
	}
	delete(s.sends.hub.status, "u")
	s.filamentSlots.doc = nil
	if out := get(); out["online"] != false || !reflect.DeepEqual(out["slots"], want) {
		t.Fatalf("offline report = %+v", out)
	}
}

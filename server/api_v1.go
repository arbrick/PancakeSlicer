package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

func apiPath(path string) (string, bool) {
	switch path {
	case "/healthz", "/about", "/openapi.json", "/llms.txt":
		return "/api" + path, true
	case "/.well-known/api-catalog":
		return "/api/api-catalog", true
	}
	tail, ok := strings.CutPrefix(path, "/api/v1/")
	if !ok {
		return path, false
	}
	resource, rest, _ := strings.Cut(tail, "/")
	switch resource {
	case "slices":
		resource = "jobs"
		if id, artifact, ok := strings.Cut(rest, "/"); ok && artifact == "gcode" {
			rest = id + "/download"
		}
	case "files":
		resource = "blobs"
	case "sessions":
		resource = "access"
	}
	if rest != "" {
		resource += "/" + rest
	}
	return "/api/" + resource, true
}

func versionedResponse(w http.ResponseWriter) bool {
	for {
		if writer, ok := w.(*requestWriter); ok {
			return writer.problem
		}
		wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = wrapper.Unwrap()
	}
}

func keepsOriginalCode(w http.ResponseWriter) bool {
	for {
		if writer, ok := w.(*requestWriter); ok {
			return writer.originalCode
		}
		wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = wrapper.Unwrap()
	}
}

func writeProblem(w http.ResponseWriter, status int, value any) {
	extra := map[string]any{}
	if raw, err := json.Marshal(value); err == nil {
		_ = json.Unmarshal(raw, &extra)
	}
	title := http.StatusText(status)
	detail, _ := extra["error"].(string)
	if detail == "" {
		detail, _ = extra["message"].(string)
	}
	if detail == "" {
		detail = title
	}
	code, _ := extra["code"].(string)
	if keepsOriginalCode(w) && code != "" {
		extra["original_code"] = code
	}
	switch {
	case status == 401:
		code = "unauthorized"
	case status == 403:
		code = "forbidden"
	case status == 404:
		code = "not_found"
	case status == 410:
		code = "expired"
	case code == "mode_incompatible":
		code = "method_unavailable"
		extra["allowed"] = extra["allowed_modes"]
	case code == "blob_missing":
		code = "file_missing"
	case code == "resolve_failed" || code == "profile_unknown":
		code = "profile_unresolved"
	case status == 400:
		if code != "" && code != "http_invalid" {
			extra["reason"] = code
		}
		code = "invalid_request"
	case code == "":
		code = "request_failed"
	}
	extra["type"], extra["title"], extra["status"], extra["detail"], extra["code"] = "about:blank", title, status, detail, code
	if extra["recovery"] == nil && extra["step"] != nil {
		extra["recovery"] = extra["step"]
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(extra)
}

func waitForJob(ctx context.Context, job *Job) {
	for {
		job.mu.Lock()
		state, changed := job.state, job.changed
		job.mu.Unlock()
		if state.Finished() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

func waitPreference(r *http.Request) time.Duration {
	for _, header := range r.Header.Values("Prefer") {
		for _, entry := range strings.Split(header, ",") {
			name, raw, ok := strings.Cut(strings.TrimSpace(strings.SplitN(entry, ";", 2)[0]), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(name), "wait") {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSpace(raw))
			if err == nil && n > 0 {
				return time.Duration(min(n, 60)) * time.Second
			}
		}
	}
	return 0
}

type SliceView struct {
	JobView
	Links  map[string]string `json:"links"`
	Result *SliceResult      `json:"result,omitempty"`
}

func apiBase(r *http.Request) string {
	return strings.TrimSuffix(requestCookiePath(r), "/") + "/api/v1"
}

func sliceView(r *http.Request, j *Job) SliceView {
	v := j.View()
	v.Request.Session = ""
	base := apiBase(r) + "/slices/" + j.ID
	v.State = v.LifecycleState
	v.EventsURL = base + "/events"
	if v.DownloadURL != "" {
		v.DownloadURL = base + "/gcode"
	}
	links := map[string]string{"self": base, "events": v.EventsURL, "gcode": base + "/gcode", "moves": base + "/moves", "inspect": base + "/inspect", "render": base + "/render"}
	view := SliceView{JobView: v, Links: links, Result: sliceResult(j, v)}
	if r.URL.Query().Get("full") != "1" {
		if !overlayOutput(view.Request.Output) {
			view.Slice = nil
		}
		view.Request.Overrides, view.Request.ProjectSettings = nil, nil
		if sub := view.Request.Submission; sub != nil {
			compact := *sub
			compact.Profiles = submittedConfig{}.Profiles
			view.Request.Submission = &compact
		}
	}
	return view
}

type sliceFilament struct {
	Slot string  `json:"slot,omitempty"`
	Type string  `json:"type,omitempty"`
	G    float64 `json:"g"`
	MM   float64 `json:"mm"`
}

type SliceResult struct {
	TimeS     float64         `json:"time_s"`
	Method    string          `json:"method"`
	File      string          `json:"file,omitempty"`
	Bytes     int64           `json:"bytes"`
	Filament  []sliceFilament `json:"filament"`
	Clearance struct {
		Checked bool   `json:"checked"`
		Verdict string `json:"verdict"`
		Hits    int    `json:"hits"`
	} `json:"clearance"`
	Warnings []string `json:"warnings"`
}

type sliceRecord struct {
	Statistics *struct {
		Grams     float64 `json:"total_weight_g"`
		MM        float64 `json:"total_used_filament_mm"`
		Extruders []struct {
			ID int     `json:"extruder_id"`
			G  float64 `json:"used_filament_g"`
			MM float64 `json:"used_filament_mm"`
		} `json:"per_extruder"`
	} `json:"statistics"`
	Text   map[string]string `json:"text_summary"`
	Inputs struct {
		Mode string `json:"mode"`
	} `json:"inputs"`
	Report struct {
		Clearance struct {
			Checked bool `json:"checked"`
			Hits    int  `json:"hits"`
		} `json:"clearance"`
	} `json:"nonplanar_report"`
	Warnings []string `json:"object_warnings"`
}

func sliceResult(j *Job, view JobView) *SliceResult {
	if !view.LifecycleState.Finished() {
		return nil
	}
	var record sliceRecord
	if json.Unmarshal(view.Slice, &record) != nil || record.Statistics == nil {
		return nil
	}
	result := &SliceResult{
		Method:   cmp.Or(record.Inputs.Mode, "off"),
		Filament: make([]sliceFilament, 0, len(record.Statistics.Extruders)),
		Warnings: append([]string{}, record.Warnings...),
	}
	result.TimeS, _ = strconv.ParseFloat(record.Text["estimated_time_s"], 64)
	result.Clearance.Checked = record.Report.Clearance.Checked
	result.Clearance.Hits = record.Report.Clearance.Hits
	result.Clearance.Verdict = "unchecked"
	switch {
	case view.ErrorCode == "could_not_curve" || view.ErrorCode == "collision_refused":
		result.Clearance.Verdict = "refused"
	case len(record.Warnings) > 0 || result.Clearance.Hits > 0:
		result.Clearance.Verdict = "warn"
	case result.Clearance.Checked:
		result.Clearance.Verdict = "clear"
	}
	for _, extruder := range record.Statistics.Extruders {
		f := sliceFilament{G: extruder.G, MM: extruder.MM}
		if lib := j.Request.Library; lib != nil && extruder.ID >= 0 && extruder.ID < len(lib.Slots) {
			f.Slot = lib.Slots[extruder.ID]
		}
		if sub := j.Request.Submission; sub != nil && extruder.ID >= 0 && extruder.ID < len(sub.Profiles.Filaments) {
			if profile := sub.Profiles.Filaments[extruder.ID]; profile != nil {
				f.Type = firstText(profile.Config["filament_type"])
			}
		}
		result.Filament = append(result.Filament, f)
	}
	if view.LifecycleState == StateDone {
		result.File = view.Filename
		if st, err := os.Stat(j.OutputPath(j.Request.Output)); err == nil {
			result.Bytes = st.Size()
		}
	}
	return result
}

func (s *Server) writeSliceAccepted(w http.ResponseWriter, r *http.Request, j *Job) {
	if versionedResponse(w) {
		w.Header().Set("Location", apiBase(r)+"/slices/"+j.ID)
		s.writeSliceStatus(w, r, j, true)
		return
	}
	w.Header().Set("Location", "/api/jobs/"+j.ID)
	writeJSON(w, 202, map[string]string{"id": j.ID})
}

func (s *Server) writeSliceStatus(w http.ResponseWriter, r *http.Request, j *Job, created bool) {
	wait := waitPreference(r)
	if wait > 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		w.Header().Set("Preference-Applied", "wait="+strconv.Itoa(int(wait.Seconds())))
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		defer cancel()
		waitForJob(ctx, j)
	}
	status := http.StatusOK
	view := sliceView(r, j)
	if created && (wait == 0 || !view.State.Finished()) {
		status = http.StatusAccepted
	}
	if r.URL.Query().Get("request") == "0" {
		writeJSON(w, status, struct {
			SliceView
			Request *struct{} `json:"request,omitempty"`
		}{SliceView: view})
		return
	}
	writeJSON(w, status, view)
}

func (s *Server) v1Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/blobs", s.uploadFile)
	mux.HandleFunc("GET /api/jobs", s.listSlices)
	mux.HandleFunc("GET /api/methods", func(w http.ResponseWriter, r *http.Request) {
		var config map[string]any
		if name := r.URL.Query().Get("printer"); name != "" {
			variant := s.inlineVariant(&ProfileRef{Name: name})
			if variant == "" {
				if lib, err := s.libraryDocument(); err == nil {
					for _, printer := range lib.Printers {
						if printer.Live() && (printer.ID == name || printer.Name == name) && len(printer.Nozzles) > 0 {
							variant = printer.Nozzles[0].Variant
							break
						}
					}
				}
			}
			if p := s.catalog.Machine(variant); p != nil {
				config = decodeMethodConfig(p.Config)
			} else {
				fail(w, 422, "http_invalid", "Couldn't find that printer.")
				return
			}
		}
		writeJSON(w, 200, s.methodDecisions(config))
	})
	for path, kind := range map[string]string{"printers": "printers", "processes": "prints", "filaments": "filaments"} {
		kind := kind
		mux.HandleFunc("GET /api/"+path, func(w http.ResponseWriter, r *http.Request) {
			lib, err := s.libraryDocument()
			if err != nil {
				fail(w, 503, "http_internal", "Profile storage isn't available right now.")
				return
			}
			var records any
			switch kind {
			case "printers":
				records = lib.Printers
			case "prints":
				records = lib.Processes
			case "filaments":
				records = lib.Filaments
			}
			writeJSON(w, 200, map[string]any{"library": records, "catalog": s.catalog.List(kind)})
		})
	}
	mux.HandleFunc("GET /api/api-catalog", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/linkset+json")
		_ = json.NewEncoder(w).Encode(map[string]any{"linkset": []any{map[string]any{"anchor": apiBase(r), "service-desc": []any{map[string]string{"href": apiBase(r) + "/openapi.json", "type": "application/json"}}}}})
	})
	mux.HandleFunc("GET /api/llms.txt", func(w http.ResponseWriter, r *http.Request) {
		base := apiBase(r)
		var b strings.Builder
		fmt.Fprintf(&b, "# PancakeSlicer\n\nOpenAPI spec: %s/openapi.json\n\n", base)
		fmt.Fprintf(&b, "Quick slice: POST %[1]s/files with your model bytes, then POST %[1]s/slices with {\"files\":[{\"name\",\"sha256\"}],\"printer\",\"process\",\"filaments\"}. Poll GET %[1]s/slices/{id} using Prefer: wait=60, then grab the result at GET %[1]s/slices/{id}/gcode.\n\n", base)
		fmt.Fprintf(&b, "Auth: pass Authorization: Bearer <token> when tokens are enabled. Scopes are read, slice, print, and admin (slice and print include read; admin includes everything). Need a one-time URL? POST %s/tickets gives you a single-use ?ticket= for read GETs.\n\nErrors return application/problem+json with a stable code and a recovery hint.\n\n## Endpoints\n\n", base)
		for _, op := range apiOperations() {
			fmt.Fprintf(&b, "%s %s%s %s", strings.ToUpper(op.method), base, op.path, op.id)
			if scope := op.scope(); scope != "" {
				fmt.Fprintf(&b, " [%s]", scope)
			}
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "\nBambuddy & Orca slicer-api clients: %s<slice token>/\n\n## CLI\n\n", strings.TrimSuffix(requestCookiePath(r), "/")+compatPrefix)
		b.WriteString(cliHelp)
		b.WriteString("\n")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(b.String()))
	})
	mux.HandleFunc("GET /api/openapi.json", s.openAPI)
	mux.HandleFunc("GET /api/printers/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if s.sends.printer(id) == nil {
			fail(w, 404, "printer_isnt_connected_add")
			return
		}
		status, ok := s.sends.hub.watched(r.Context(), id, 10*time.Second, func(st PrinterStatus) bool { return st.State != "connecting" })
		if !ok {
			status = PrinterStatus{Printer: id, State: "unknown"}
		}
		status.Job = s.deviceJob(status)
		writeJSON(w, 200, status)
	})
}

func (s *Server) listSlices(w http.ResponseWriter, r *http.Request) {
	owner := ""
	if t := requestToken(r); t != nil && !t.allows("admin") {
		owner = t.ID
	}
	s.jobs.mu.Lock()
	jobs := make([]*Job, 0, len(s.jobs.jobs))
	for _, j := range s.jobs.jobs {
		if owner == "" || j.Owner == owner {
			jobs = append(jobs, j)
		}
	}
	s.jobs.mu.Unlock()
	views := make([]SliceView, 0, len(jobs))
	for _, j := range jobs {
		views = append(views, sliceView(r, j))
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Created.After(views[j].Created) })
	writeJSON(w, 200, views)
}

func logRequestPath(path string) string {
	if rest, ok := strings.CutPrefix(path, compatPrefix); ok {
		if _, suffix, ok := compatTokenSegment(rest); ok {
			return compatPrefix + "[redacted]/" + suffix
		}
	}
	return path
}

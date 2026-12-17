package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/OrcaSlicer/OrcaSlicer/server/resolve"
	"io"
	"maps"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const compatPrefix = "/compat/orca-slicer-api/"

var compatEndpoints = []string{"health", "slice", "profiles"}

type responseRecorder struct {
	Code   int
	header http.Header
	Body   bytes.Buffer
}

func newResponseRecorder() *responseRecorder {
	return &responseRecorder{Code: 200, header: http.Header{}}
}

func (r *responseRecorder) Header() http.Header { return r.header }
func (r *responseRecorder) Write(b []byte) (int, error) {
	return r.Body.Write(b)
}
func (r *responseRecorder) WriteHeader(code int) { r.Code = code }

func compatTokenSegment(rest string) (string, string, bool) {
	first, tail, _ := strings.Cut(rest, "/")
	if first == "" || slices.Contains(compatEndpoints, first) {
		return "", rest, false
	}
	return first, tail, true
}

type compatProgress struct {
	job     string
	plate   int
	updated time.Time
	stage   string
	total   int
	percent int
}

func compatError(w http.ResponseWriter, status int, message, details string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"message": message, "details": details})
}

func (s *Server) compatHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, compatPrefix)
		w.Header().Set("Cache-Control", "no-store")
		var token *Token
		if first, tail, ok := compatTokenSegment(rest); ok {
			token = s.tokens.bySecret(first)
			rest = tail
		} else {
			token = s.tokens.identify(r)
		}
		if s.tokens.required() && rest != "health" {
			if token == nil {
				compatError(w, 401, "Slice token needed", "Put your slice token in the sidecar URL.")
				return
			}
			if !token.allows("slice") {
				compatError(w, 403, "This token can't slice", "Use a token with the slice scope.")
				return
			}
		}
		if token != nil {
			r = withToken(r, token)
		}
		switch {
		case r.Method == "GET" && rest == "health":
			about := buildAbout(s.cfg)
			writeJSON(w, 200, map[string]any{"status": "ok", "version": about.Version,
				"checks": map[string]any{"pancakeslicer": map[string]any{"version": about.Version, "status": "ok"}}})
		case r.Method == "POST" && rest == "slice":
			s.compatSlice(w, r)
		case r.Method == "GET" && strings.HasPrefix(rest, "slice/progress/"):
			s.compatSliceProgress(w, r, strings.TrimPrefix(rest, "slice/progress/"))
		case r.Method == "GET" && rest == "profiles/bundled":
			s.compatBundled(w)
		case r.Method == "POST" && rest == "profiles/resolve":
			s.compatResolve(w, r)
		default:
			compatError(w, 404, "Couldn't find that endpoint", r.Method+" "+rest)
		}
	})
}

func readProfilePart(r *http.Request, field string) ([]map[string]json.RawMessage, error) {
	var out []map[string]json.RawMessage
	read := func(raw []byte) error {
		var p map[string]json.RawMessage
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("%s isn't a valid JSON profile", field)
		}
		out = append(out, p)
		return nil
	}
	for _, fh := range r.MultipartForm.File[field] {
		f, err := fh.Open()
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, 4<<20))
		f.Close()
		if err == nil {
			err = read(raw)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, v := range r.MultipartForm.Value[field] {
		if err := read([]byte(v)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func projectProfiles(path string) (printer map[string]json.RawMessage, process map[string]json.RawMessage, filaments []map[string]json.RawMessage) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, nil, nil
	}
	defer z.Close()
	var config map[string]json.RawMessage
	for _, f := range z.File {
		if f.Name == "Metadata/project_settings.config" {
			if rc, err := f.Open(); err == nil {
				json.NewDecoder(io.LimitReader(rc, 16<<20)).Decode(&config)
				rc.Close()
			}
		}
	}
	if config == nil {
		return nil, nil, nil
	}
	pick := func(keys ...string) map[string]json.RawMessage {
		out := map[string]json.RawMessage{}
		for _, k := range keys {
			if v, ok := config[k]; ok {
				out[k] = v
			}
		}
		return out
	}
	printer = pick("printer_model", "nozzle_diameter")
	printer["inherits"] = config["printer_settings_id"]
	group := listText(config["inherits_group"])
	if len(group) > 0 && group[len(group)-1] != "" {
		printer["inherits"], _ = json.Marshal(group[len(group)-1])
	}
	process = map[string]json.RawMessage{"name": config["print_settings_id"]}
	if len(group) > 0 {
		process["name"], _ = json.Marshal(group[0])
	}
	types := stringList(config["filament_type"])
	for i, name := range stringList(config["filament_settings_id"]) {
		f := map[string]json.RawMessage{}
		f["inherits"], _ = json.Marshal(name)
		if i < len(types) {
			f["filament_type"], _ = json.Marshal(types[i])
		}
		filaments = append(filaments, f)
	}
	return printer, process, filaments
}

func (s *Server) compatSlice(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadSize)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			compatError(w, 413, "Oops! That file is too big", fmt.Sprintf("The upload limit is %d MB.", s.cfg.MaxUploadSize>>20))
			return
		}
		compatError(w, 400, "Couldn't read that upload", err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	files := r.MultipartForm.File["file"]
	if len(files) != 1 {
		compatError(w, 400, "Send one model in the file field", "")
		return
	}
	fh := files[0]
	name := filepath.Base(strings.ReplaceAll(fh.Filename, "\\", "/"))
	if strings.HasSuffix(strings.ToLower(name), ".gcode.3mf") {
		name = name[:len(name)-len(".gcode.3mf")] + ".3mf"
	}
	f, err := fh.Open()
	if err != nil {
		compatError(w, 400, "Couldn't read that upload", err.Error())
		return
	}
	sum, err := s.blobs.save(f, "")
	f.Close()
	if err != nil {
		compatError(w, 507, "Couldn't store the model", "")
		return
	}
	printers, err1 := readProfilePart(r, "printerProfile")
	processes, err2 := readProfilePart(r, "presetProfile")
	filaments, err3 := readProfilePart(r, "filamentProfile")
	if err := errors.Join(err1, err2, err3); err != nil {
		compatError(w, 400, "That profile didn't look right", err.Error())
		return
	}
	spec := SliceSpec{Files: []SpecFile{{Name: name, SHA256: sum}}, Output: "gcode"}
	switch strings.ToLower(r.FormValue("exportType")) {
	case "3mf", "gcode.3mf":
		spec.Output = "gcode.3mf"
	}
	if len(printers) == 0 && len(processes) == 0 && len(filaments) == 0 &&
		strings.EqualFold(filepath.Ext(name), ".3mf") {
		printer, process, fl := projectProfiles(s.blobs.path(sum))
		if printer != nil {
			spec.embeddedProfiles = true
			printers, processes, filaments = []map[string]json.RawMessage{printer}, []map[string]json.RawMessage{process}, fl
		}
	}
	if len(printers) != 1 || len(processes) > 1 || len(filaments) > 16 {
		compatError(w, 400, "Wrong number of profiles", "Send one printer, up to one process, and up to 16 filaments.")
		return
	}
	spec.Printer = &ProfileRef{Inline: printers[0]}
	if len(processes) > 0 {
		spec.Process = &ProfileRef{Inline: processes[0]}
	}
	if len(filaments) > 0 {
		spec.Filaments = &FilamentRefs{}
		for _, f := range filaments {
			spec.Filaments.List = append(spec.Filaments.List, ProfileRef{Inline: f})
		}
	}
	plate := 0
	if raw := r.FormValue("plate"); raw != "" && strings.EqualFold(filepath.Ext(name), ".3mf") {
		if plate, err = strconv.Atoi(raw); err != nil || plate < 1 {
			compatError(w, 400, "Plate needs to be a positive number", raw)
			return
		}
		spec.PlateIndex = &plate
	}
	var ignored []string
	for _, flag := range []string{"arrange", "orient"} {
		if raw := r.FormValue(flag); raw != "" {
			value, err := strconv.ParseBool(raw)
			if err != nil {
				compatError(w, 400, "Bad "+flag+" value", "Expected true or false.")
				return
			}
			if flag == "orient" {
				spec.Orient = value
			} else if value {
				spec.Arrange = true
			}
		}
	}
	admission := newResponseRecorder()
	j := s.submitSpec(admission, r, &spec)
	if j == nil {
		var failure struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(admission.Body.Bytes(), &failure)
		compatError(w, admission.Code, "Couldn't slice the model", cmp.Or(failure.Error, failure.Message))
		return
	}
	if id := r.FormValue("requestId"); id != "" && len(id) <= 200 {
		s.compatJobs.Range(func(k, v any) bool {
			if j := s.jobs.Get(v.(compatProgress).job); (j == nil || j.View().LifecycleState.Finished()) && time.Since(v.(compatProgress).updated) > time.Hour {
				s.compatJobs.CompareAndDelete(k, v)
			}
			return true
		})
		s.compatJobs.Store(id, compatProgress{job: j.ID, plate: max(plate, 1), updated: time.Now()})
	}
	http.NewResponseController(w).SetReadDeadline(time.Time{})
	waitForJob(r.Context(), j)
	if r.Context().Err() != nil {
		return
	}
	v := j.View()
	switch {
	case v.State != StateDone:
		compatError(w, 500, "Slicing didn't finish", v.Error)
		return
	case j.curveRefusal() != "":
		compatError(w, 422, "Hold on—that path hits the print head", j.curveRefusal())
		return
	}
	out, err := os.Open(j.OutputPath(j.Request.Output))
	if err != nil {
		compatError(w, 500, "Couldn't find the sliced file", err.Error())
		return
	}
	defer out.Close()
	writeSliceStatistics(w, v.Slice)
	ignored = append(ignored, j.Request.IgnoredSettings...)
	if len(ignored) > 0 {
		w.Header().Set("X-Ignored-Settings", strings.Join(ignored, ","))
	}
	w.Header().Set("X-Slice-Id", j.ID)
	ext := map[bool]string{true: ".gcode.3mf", false: ".gcode"}[spec.Output == "gcode.3mf"]
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": outputBase(j.Request) + ext}))
	w.Header().Set("Content-Type", map[bool]string{true: "model/3mf", false: "text/x.gcode"}[spec.Output == "gcode.3mf"])
	http.ServeContent(w, r, outputBase(j.Request)+ext, time.Time{}, out)
}

var compatStages = []struct {
	name   string
	weight float64
}{{"preparing", 5}, {"slice", 60}, {"export", 15}, {"verify", 10}, {"json", 3}, {"package", 5}, {"storing", 2}}

func (s *Server) compatSliceProgress(w http.ResponseWriter, r *http.Request, id string) {
	value, ok := s.compatJobs.Load(id)
	if !ok {
		compatError(w, 404, "No progress yet for that request", id)
		return
	}
	p := value.(compatProgress)
	j := s.jobs.Get(p.job)
	if j == nil || !s.ownsJob(r, j) {
		compatError(w, 404, "No progress yet for that request", id)
		return
	}
	v := j.View()
	total, done := 0.0, true
	for _, st := range compatStages {
		if st.name == v.Stage {
			pct := 0.0
			if v.Progress != nil {
				pct = *v.Progress
			}
			total += st.weight * pct / 100
			done = false
			break
		}
		total += st.weight
	}
	if done && !v.LifecycleState.Finished() {
		total = 0
	}
	if v.State == StateDone {
		total = 100
	}
	stage := map[string]string{"preparing": "Preparing", "slice": "Slicing", "export": "Generating G-code", "verify": "Checking head clearance",
		"json": "Writing the report", "package": "Packaging", "storing": "Storing"}[v.Stage]
	if stage == "" {
		stage = string(v.State)
	}
	plate := 0.0
	if v.Progress != nil {
		plate = *v.Progress
	}
	if next := (compatProgress{job: p.job, plate: p.plate, updated: time.Now(), stage: stage, total: int(total), percent: int(plate)}); next.stage != p.stage || next.total != p.total || next.percent != p.percent {
		if s.compatJobs.CompareAndSwap(id, value, next) {
			p = next
		}
	}
	writeJSON(w, 200, map[string]any{"stage": p.stage, "total_percent": p.total, "plate_percent": p.percent, "plate_index": p.plate, "plate_count": 1,
		"updated_at": p.updated.UTC().Format(time.RFC3339)})
}

func (s *Server) compatBundled(w http.ResponseWriter) {
	type entry struct {
		Name       string   `json:"name"`
		BaseID     string   `json:"base_id"`
		Compatible []string `json:"compatible_printers,omitempty"`
		Material   string   `json:"filament_type,omitempty"`
	}
	printers, processes, filaments := []entry{}, []entry{}, []entry{}
	for _, id := range s.catalog.Order("printers") {
		for _, variant := range s.catalog.Printers[id].Variants {
			printers = append(printers, entry{Name: variant.ID, BaseID: variant.ID})
		}
	}
	for _, kind := range []string{"prints", "filaments"} {
		for _, id := range s.catalog.Order(kind) {
			product := productOf(s.catalog, kind, id)
			for _, tuning := range product.Tunings {
				row := entry{Name: cmp.Or(tuning.Source.Name, id), BaseID: cmp.Or(tuning.Source.FilamentID, id), Compatible: tuning.Fits}
				if kind == "prints" {
					processes = append(processes, row)
				} else {
					row.Material = product.Type
					filaments = append(filaments, row)
				}
			}
		}
	}
	sort.Slice(printers, func(i, j int) bool { return printers[i].Name < printers[j].Name })
	writeJSON(w, 200, map[string]any{"printer": printers, "process": processes, "filament": filaments})
}

func (s *Server) compatResolve(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Category string                     `json:"category"`
		Profile  map[string]json.RawMessage `json:"profile"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&in) != nil || in.Profile == nil {
		compatError(w, 400, "Send a category and a profile", "")
		return
	}
	ref := &ProfileRef{Inline: in.Profile}
	var base *resolve.Preset
	switch in.Category {
	case "printer", "machine":
		base = s.catalog.Machine(s.inlineVariant(ref))
	case "process", "print", "filament":
		kind := "prints"
		if in.Category == "filament" {
			kind = "filaments"
		}
		if product := productOf(s.catalog, kind, s.profileProduct(kind, ref)); product != nil {
			variant := ""
			inherits := firstText(in.Profile["inherits"])
			for _, tuning := range product.Tunings {
				if tuning.Source.Name == inherits && len(tuning.Fits) > 0 {
					variant = tuning.Fits[0]
					break
				}
			}
			base = s.catalog.Resolve(kind, product.ID, variant)
		}
	default:
		compatError(w, 400, "Category needs to be printer, process, or filament", "")
		return
	}
	if base == nil && firstText(in.Profile["inherits"]) != "" {
		compatError(w, 422, "Couldn't resolve that profile", "No matching bundled parent found.")
		return
	}
	out := map[string]json.RawMessage{}
	if base != nil {
		maps.Copy(out, base.Config)
	}
	maps.Copy(out, in.Profile)
	out["inherits"] = json.RawMessage(`""`)
	writeJSON(w, 200, map[string]any{"profile": out})
}

func writeSliceStatistics(w http.ResponseWriter, raw json.RawMessage) {
	var record sliceRecord
	if json.Unmarshal(raw, &record) != nil || record.Statistics == nil {
		return
	}
	seconds, _ := strconv.ParseFloat(record.Text["estimated_time_s"], 64)
	w.Header().Set("X-Print-Time-Seconds", strconv.FormatFloat(seconds, 'f', 0, 64))
	w.Header().Set("X-Filament-Used-g", strconv.FormatFloat(record.Statistics.Grams, 'f', 2, 64))
	w.Header().Set("X-Filament-Used-mm", strconv.FormatFloat(record.Statistics.MM, 'f', 1, 64))
}

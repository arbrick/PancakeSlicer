package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/OrcaSlicer/OrcaSlicer/server/resolve"
)

type SliceSpec struct {
	embeddedProfiles       bool
	Operation              string                     `json:"operation,omitempty"`
	Output                 string                     `json:"output,omitempty"`
	Filename               string                     `json:"filename,omitempty"`
	ExportFormat           string                     `json:"export_format,omitempty"`
	BooleanOp              string                     `json:"boolean_op,omitempty"`
	Cut                    string                     `json:"cut,omitempty"`
	CutKeep                string                     `json:"cut_keep,omitempty"`
	CutConnectors          string                     `json:"cut_connectors,omitempty"`
	CutDovetail            string                     `json:"cut_dovetail,omitempty"`
	Priority               string                     `json:"priority,omitempty"`
	Calib                  string                     `json:"calib,omitempty"`
	CalibParams            string                     `json:"calib_params,omitempty"`
	CalibHead              string                     `json:"calib_head,omitempty"`
	Text                   string                     `json:"text,omitempty"`
	Font                   string                     `json:"font,omitempty"`
	Align                  string                     `json:"align,omitempty"`
	At                     string                     `json:"at,omitempty"`
	Normal                 string                     `json:"normal,omitempty"`
	Up                     string                     `json:"up,omitempty"`
	ForcePlanar            bool                       `json:"force_planar,omitempty"`
	Floating               bool                       `json:"floating,omitempty"`
	AllowMixedTemperatures bool                       `json:"allow_mixed_temperatures,omitempty"`
	UseSurface             bool                       `json:"use_surface,omitempty"`
	CutPlaceLower          bool                       `json:"cut_place_lower,omitempty"`
	Bold                   bool                       `json:"bold,omitempty"`
	Italic                 bool                       `json:"italic,omitempty"`
	Outside                bool                       `json:"outside,omitempty"`
	Arrange                bool                       `json:"arrange,omitempty"`
	Orient                 bool                       `json:"orient,omitempty"`
	ArrangeSpacing         float64                    `json:"arrange_spacing,omitempty"`
	SupportFinsNozzle      float64                    `json:"support_fins_nozzle,omitempty"`
	SupportFinsLayer       float64                    `json:"support_fins_layer_height,omitempty"`
	SimplifyRatio          float64                    `json:"simplify_ratio,omitempty"`
	SimplifyMaxError       float64                    `json:"simplify_max_error,omitempty"`
	DracoBits              int                        `json:"draco_bits,omitempty"`
	SimplifyTriangles      int                        `json:"simplify_triangles,omitempty"`
	Budget                 *float64                   `json:"budget,omitempty"`
	Angle                  *float64                   `json:"angle,omitempty"`
	DepthValue             *float64                   `json:"depth,omitempty"`
	SizeValue              *float64                   `json:"size,omitempty"`
	LineSpacingValue       *float64                   `json:"line_spacing,omitempty"`
	CharGapValue           *float64                   `json:"char_gap,omitempty"`
	ArrangeRotation        *bool                      `json:"arrange_rotation,omitempty"`
	ArrangeMultiMaterials  *bool                      `json:"arrange_multi_materials,omitempty"`
	PlateIndex             *int                       `json:"plate_index,omitempty"`
	Events                 []string                   `json:"events,omitempty"`
	Files                  []SpecFile                 `json:"files,omitempty"`
	Library                *resolve.Request           `json:"library,omitempty"`
	ProjectInstances       []projectInstance          `json:"project_instances,omitempty"`
	Printer                *ProfileRef                `json:"printer,omitempty"`
	Process                *ProfileRef                `json:"process,omitempty"`
	Filaments              *FilamentRefs              `json:"filaments,omitempty"`
	Slot                   string                     `json:"slot,omitempty"`
	Slots                  []string                   `json:"slots,omitempty"`
	Method                 string                     `json:"method,omitempty"`
	Settings               map[string]json.RawMessage `json:"settings,omitempty"`
	Plate                  json.RawMessage            `json:"plate,omitempty"`
	ProjectEdits           json.RawMessage            `json:"project_edits,omitempty"`
	ProjectSettings        json.RawMessage            `json:"project_settings,omitempty"`
}

type SpecFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256,omitempty"`
	URL    string `json:"url,omitempty"`
}

func numberValue(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

const maxSpecBytes = 16 << 20

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > maxSpecBytes {
		fail(w, http.StatusRequestEntityTooLarge, "upload_larger_than_servers")
		return
	}
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(uploadIdleTimeout)
	if err := controller.SetReadDeadline(deadline); err != nil {
		fail(w, 500, "couldnt_set_upload_timeout")
		return
	}
	defer controller.SetReadDeadline(time.Time{})
	r.Body = &uploadBody{ReadCloser: http.MaxBytesReader(w, r.Body, maxSpecBytes),
		controller: controller, rate: s.cfg.UploadMinRate, rateDeadline: deadline}
	var spec SliceSpec
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	parseErr := decoder.Decode(&spec)
	if parseErr == nil {
		if err := decoder.Decode(new(any)); err != io.EOF {
			parseErr = errors.New("send a single JSON object")
		}
	}
	if err := parseErr; err != nil {
		var tooLarge *http.MaxBytesError
		var timeout net.Error
		status := 400
		if errors.As(err, &tooLarge) {
			status = 413
		}
		if errors.As(err, &timeout) && timeout.Timeout() {
			status = http.StatusRequestTimeout
			w.Header().Set("Connection", "close")
			fail(w, status, "upload_took_too_long")
			return
		}
		fail(w, status, "invalid_file_upload", err.Error())
		return
	}

	for _, raw := range []*json.RawMessage{&spec.Plate, &spec.ProjectEdits, &spec.ProjectSettings} {
		if string(bytes.TrimSpace(*raw)) == "null" {
			*raw = nil
		}
	}
	controller.SetReadDeadline(time.Time{})
	if j := s.submitSpec(w, r, &spec); j != nil {
		s.writeSliceAccepted(w, r, j)
	}
}

func (s *Server) fetchSpecURL(r *http.Request, link string) ([]byte, string, bool, error) {
	select {
	case urlImportSlots <- struct{}{}:
	default:
		return nil, "", true, nil
	}
	defer func() { <-urlImportSlots }()
	data, name, err := urlFetch(r.Context(), urlImportClient(), link, "", min(s.cfg.MaxUploadSize, urlImportLimit))
	return data, name, false, err
}

func jobUsedSlots(spec *SliceSpec, slots int, sent []int) ([]int, error) {
	if plate := spec.Plate; len(plate) > 0 {
		used, err := resolve.PlateUsedSlots(plate, slots)
		if err != nil {
			return nil, errors.New("The plate needs at least one model on it.")
		}
		return used, nil
	}
	files := spec.Files
	if len(files) > 0 && strings.EqualFold(filepath.Ext(files[0].Name), ".3mf") {
		if len(sent) > 0 && !slices.ContainsFunc(sent, func(n int) bool { return n < 1 || n > slots }) {
			return sent, nil
		}
		all := make([]int, slots)
		for i := range all {
			all[i] = i + 1
		}
		return all, nil
	}
	return []int{1}, nil
}

func (s *Server) jobPlateSettings(spec *SliceSpec) []byte {
	if plate := spec.Plate; len(plate) > 0 {
		return plate
	}
	files := spec.Files
	if len(files) == 0 || !strings.EqualFold(filepath.Ext(files[0].Name), ".3mf") || !blobDigest.MatchString(files[0].SHA256) {
		return nil
	}
	data, err := os.ReadFile(s.blobs.path(files[0].SHA256))
	if err != nil {
		return nil
	}
	return archivePlate(data)
}

func idempotencyScope(r *http.Request) string {
	if t := requestToken(r); t != nil {
		return r.URL.Path + "\x00" + t.ID
	}
	return r.URL.Path
}

func (s *Server) submitSpec(w http.ResponseWriter, r *http.Request, spec *SliceSpec) *Job {
	key, err := submissionKey(idempotencyScope(r), r.Header.Get("Idempotency-Key"))
	if err != nil {
		fail(w, 400, "http_invalid", err.Error())
		return nil
	}
	existing, finish, err := s.jobs.reserve(r.Context(), key)
	if err != nil {
		fail(w, 408, "http_timeout", err.Error())
		return nil
	}
	if existing != nil {
		return existing
	}
	var accepted *Job
	defer func() { finish(accepted) }()
	j, err := s.jobs.NewJob(s.clientIP(r))
	if err != nil {
		admissionFailure(w, err)
		return nil
	}
	j.IdempotencyKey = key
	if t := requestToken(r); t != nil {
		j.Owner = t.ID
	}
	started := false
	defer func() {
		if started {
			accepted = j
		}
		s.jobs.releaseUpload(j)
		if !started {
			os.RemoveAll(j.Dir)
		}
	}()

	for i, file := range spec.Files {
		if file.URL == "" {
			continue
		}
		if file.SHA256 != "" {
			fail(w, 400, "http_invalid", "Each file needs a sha256 or a URL.")
			return nil
		}
		data, name, busy, err := s.fetchSpecURL(r, file.URL)
		if busy {
			fail(w, 429, "two_url_imports_already")
			return nil
		}
		if err != nil {
			var failure *urlImportError
			if errors.As(err, &failure) {
				fail(w, failure.status, "import_url_refused", failure.message)
			} else if r.Context().Err() != nil {
				fail(w, 408, "url_download_timed_out")
			} else {
				fail(w, 422, "couldnt_download_model_link")
			}
			return nil
		}
		if file.Name == "" {
			spec.Files[i].Name = name
		}
		spec.Files[i].SHA256, err = s.blobs.save(bytes.NewReader(data), "")
		if err != nil {
			blobSaveFailure(w, err)
			return nil
		}
	}
	req := JobRequest{Orient: spec.Operation == "orient" || spec.Operation == "orient-scores", AutoOrient: spec.Orient, Output: spec.Output, Filename: spec.Filename}
	if v := r.Header.Get(sessionHeader); len(v) <= 256 {
		req.Session = v
	}
	if v := r.Header.Get("X-Slice-Group"); len(v) <= 256 {
		req.SliceGroup = v
	}
	if err := s.specProfiles(&req, spec); err != nil {
		code := "profile_unresolved"
		if spec.Library != nil {
			code = "resolve_failed"
		}
		if resolve.ErrorCode(err) == "slot_unpicked" {
			code = "slot_unpicked"
		}
		libraryFailure(w, 422, code, err.Error(), "choose_profiles", 0)
		return nil
	}
	if spec.Arrange && (len(spec.Plate) > 0 || len(spec.Files) > 1 ||
		len(spec.Files) == 1 && strings.EqualFold(filepath.Ext(spec.Files[0].Name), ".3mf")) {
		req.IgnoredSettings = append(req.IgnoredSettings, "arrange")
	}
	if req.AutoOrient && len(spec.Plate) > 0 {
		fail(w, 400, "http_invalid", "orient works on one model file at a time.")
		return nil
	}
	switch op := spec.Operation; op {
	case "", "orient":
	case "orient-scores":
		req.OrientScores = true
	case "arrange":
		req.Arrange, req.ArrangeNoRotation = true, spec.ArrangeRotation != nil && !*spec.ArrangeRotation
		if v := spec.ArrangeSpacing; v != 0 {
			if v < 0 || v > 100 || math.IsNaN(v) {
				fail(w, 400, "object_spacing_must_between")
				return nil
			}
			req.ArrangeSpacing = v
		}
		if spec.ArrangeMultiMaterials != nil {
			req.ArrangeMaterials = "0"
			if *spec.ArrangeMultiMaterials {
				req.ArrangeMaterials = "1"
			}
		}
	case "support-fins":
		if req.Output != "" {
			fail(w, 400, "http_invalid", "Support Fins picks its own STL output.")
			return nil
		}
		req.SupportFins, req.Output = true, "stl"
		nozzle, layer := spec.SupportFinsNozzle, spec.SupportFinsLayer
		allowedNozzle := map[float64]bool{0.2: true, 0.25: true, 0.4: true, 0.6: true, 0.8: true, 1: true, 1.2: true, 1.4: true, 1.6: true, 1.8: true, 2: true}
		if !allowedNozzle[nozzle] {
			fail(w, 400, "http_invalid", "Support Fins nozzle needs to be 0.2, 0.25, 0.4, 0.6, 0.8, 1.0, 1.2, 1.4, 1.6, 1.8, or 2.0 mm.")
			return nil
		}
		if math.IsNaN(layer) || layer < 0.08 || layer > 0.6 {
			fail(w, 400, "http_invalid", "Support Fins layer height needs to be between 0.08 and 0.6 mm.")
			return nil
		}
		req.SupportFinsNozzle, req.SupportFinsLayer = nozzle, layer
	case "repair", "simplify":
		req.MeshOp = spec.Operation
		if req.MeshOp == "simplify" {
			v, n, e := spec.SimplifyRatio, spec.SimplifyTriangles, spec.SimplifyMaxError
			switch {
			case v != 0 && n != 0, v == 0 && n == 0 && e == 0,
				v != 0 && !(v > 0 && v <= 1),
				n < 0,
				e != 0 && !(e > 0 && e <= 10):
				fail(w, 400, "simplify_needs_simplify_ratio")
				return nil
			}
			req.SimplifyRatio, req.SimplifyTriangles, req.SimplifyMaxError = v, n, e
		}
	case "export":
		format := spec.ExportFormat
		if format != "drc" && format != "generic3mf" {
			fail(w, 400, "export_format_must_generic3mf")
			return nil
		}
		req.MeshOp, req.ExportFormat = "export", format
		if n := spec.DracoBits; n != 0 {
			if n < 0 || n > 30 || format != "drc" {
				fail(w, 400, "draco_bits_must_drc")
				return nil
			}
			req.DracoBits = n
		}
	case "boolean":
		op := spec.BooleanOp
		if op != "union" && op != "difference" && op != "intersection" {
			fail(w, 400, "boolean_op_must_union")
			return nil
		}
		req.MeshOp, req.BooleanOp = "boolean", op
	case "svg":
		args := []string{}
		for _, f := range []struct {
			key, flag string
			value     float64
			lo, hi    float64
		}{{"depth", "--depth", numberValue(spec.DepthValue), 0.01, 1000}, {"size", "--size", numberValue(spec.SizeValue), 0.1, 1000}} {
			v := f.value
			if f.key == "size" && spec.SizeValue == nil {
				continue
			}
			if math.IsNaN(v) || v < f.lo || v > f.hi {
				fail(w, 400, "must_v_v", f.key, f.lo, f.hi)
				return nil
			}
			args = append(args, f.flag, strconv.FormatFloat(v, 'f', -1, 64))
		}
		req.MeshOp, req.Text = "svg", args
		if spec.UseSurface {
			surface, err := surfaceArgs(spec)
			if err != nil {
				fail(w, 400, "http_invalid", err.Error())
				return nil
			}
			req.TextSurface = surface
		}
	case "text":
		args, err := textArgs(spec)
		if err != nil {
			fail(w, 400, "http_invalid", err.Error())
			return nil
		}
		req.MeshOp, req.Text = "text", args
		if spec.UseSurface {
			if req.TextSurface, err = surfaceArgs(spec); err != nil {
				fail(w, 400, "http_invalid", err.Error())
				return nil
			}
		}
	case "explode":
		req.Explode = true
	case "wipe-tower":
		req.WipeTower = true
	case "cut":
		req.Cut, req.CutKeep, req.CutPlaceLower = spec.Cut, spec.CutKeep, spec.CutPlaceLower
		if req.CutKeep == "" {
			req.CutKeep = "both"
		}
		if !validCutPlane(req.Cut) || (req.CutKeep != "upper" && req.CutKeep != "lower" && req.CutKeep != "both") {
			fail(w, 400, "cut_needs_plane_z")
			return nil
		}
		req.CutConnectors, req.CutDovetail = spec.CutConnectors, spec.CutDovetail
		if msg := cutJoinError(req); msg != "" {
			fail(w, 400, "http_invalid", msg)
			return nil
		}
	default:
		fail(w, 400, "unrecognized_operation")
		return nil
	}
	if strings.ContainsAny(req.Filename, "/\\\r\n") || len(req.Filename) > 240 || strings.IndexFunc(req.Filename, unicode.IsControl) >= 0 || req.Filename == "." || req.Filename == ".." {
		fail(w, 400, "filename_must_basename_most")
		return nil
	}
	if req.Output == "" {
		req.Output = "gcode"
	}
	switch p := spec.Priority; p {
	case "", "normal", "interactive":
	case "low", "batch":
		req.Priority = p
	default:
		fail(w, 400, "priority_must_interactive_normal")
		return nil
	}
	if spec.ForcePlanar {
		req.ForcePlanar = true
	}
	if spec.Floating {
		req.Floating = true
	}
	if spec.AllowMixedTemperatures {
		req.AllowMixedTemperatures = true
	}
	if r.URL.Path == "/api/patch-preview" {
		budget := 2.0
		if spec.Budget != nil {
			budget = *spec.Budget
		}
		if !(budget >= 0.1 && budget <= 60) {
			fail(w, 400, "budget_must_seconds")
			return nil
		}
		req.Output, req.Priority, req.PreviewBudget = "patch-preview", "low", budget
	} else if r.URL.Path == "/api/top-surfaces/plan" {
		req.Output, req.Priority = "plan-tops", "low"
	} else if req.Output != "gcode" && req.Output != "gcode.3mf" && req.Output != "3mf" && !(req.SupportFins && req.Output == "stl") {
		fail(w, 400, "output_must_gcode_gcode")
		return nil
	}
	presets, problem := s.resolveJobProfiles(&req)
	if problem != nil {
		problem.write(w)
		return nil
	}
	req.Events = spec.Events
	if len(req.Events) > 0 {
		rawHeight := presets.machine.Config["printable_height"]
		heightText := stringValue(rawHeight)
		if heightText == "" {
			heightText = string(rawHeight)
		}
		maxHeight, _ := strconv.ParseFloat(heightText, 64)
		for _, event := range req.Events {
			text, _, hasType := strings.Cut(event, ":")
			height, err := strconv.ParseFloat(text, 64)
			if err != nil || !hasType || math.IsNaN(height) || math.IsInf(height, 0) || height <= 0 || !(height < maxHeight) {
				fail(w, 400, "event_height_must_finite")
				return nil
			}
		}
	}
	files := spec.Files
	if kind := spec.Calib; kind != "" {
		params := spec.CalibParams
		switch {
		case !calibKinds[kind]:
			fail(w, 400, "unrecognized_calibration_test_type")
		case params != "" && strings.HasPrefix(kind, "nonplanar-"):
			fail(w, 400, "http_invalid", "Oops! Those calibration parameters only work with classic calibration tests.")
		case !calibParams.MatchString(params):
			fail(w, 400, "calib_params_must_key")
		case !calibHead.MatchString(spec.CalibHead):
			fail(w, 400, "calib_head_must_head")
		case len(files) > 0 || len(spec.Plate) > 0 || req.Output == "3mf" || req.Orient:
			fail(w, 400, "calibration_takes_no_files")
		default:
			req.Calib, req.CalibParams, req.CalibHead = kind, params, spec.CalibHead
			started = s.startJob(w, j, req, presets)
			if started {
				return j
			}
		}
		return nil
	}
	if req.MeshOp == "text" && len(req.TextSurface) == 0 {
		if len(files) > 0 || len(spec.Plate) > 0 || req.Output == "3mf" {
			fail(w, 400, "text_takes_no_files")
			return nil
		}
		started = s.startJob(w, j, req, presets)
		if started {
			return j
		}
		return nil
	}
	if len(files) == 0 {
		fail(w, 400, "files_required")
		return nil
	}
	names := map[string]bool{}
	var missing []string
	editProject := len(spec.ProjectEdits) > 0 || spec.ProjectInstances != nil || len(spec.ProjectSettings) > 0
	for i, f := range files {
		name := f.Name
		ext := strings.ToLower(filepath.Ext(name))
		other := ext == ".step" || ext == ".stp" || ext == ".drc" || req.MeshOp == "svg" && ext == ".svg"
		if name == "" || len(name) > 240 || strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.ContainsAny(name, "/\\") || name != filepath.Base(name) || name == "." || name == ".." || (ext != ".stl" && ext != ".obj" && ext != ".3mf" && !other) || names[name] {
			fail(w, 400, "each_uploaded_stl_obj")
			return nil
		}
		if !blobDigest.MatchString(f.SHA256) {
			fail(w, 400, "each_file_needs_lowercase")
			return nil
		}
		names[name] = true
		req.Files = append(req.Files, name)
		writable := i == 0 && ext == ".3mf" && editProject
		if err := s.blobs.stage(f.SHA256, filepath.Join(j.Dir, "input", name), writable); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, f.SHA256)
		} else if err != nil {
			fail(w, 500, "http_internal", err.Error())
			return nil
		}
	}
	if len(missing) > 0 {
		writeJSON(w, 409, map[string]any{"error": "Re-syncing your model files with the slicing service…", "code": "blob_missing", "missing": missing})
		return nil
	}
	rawPlate := string(spec.Plate)
	if raw := rawPlate; raw != "" {
		var plate map[string]json.RawMessage
		var objects []map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &plate) != nil || json.Unmarshal(plate["objects"], &objects) != nil || len(objects) == 0 {
			fail(w, 400, "plate_needs_least_one")
			return nil
		}
		for _, obj := range objects {
			var file string
			var volumes []struct {
				File string `json:"file"`
				Type string `json:"type"`
			}
			if obj["volumes"] != nil && json.Unmarshal(obj["volumes"], &volumes) != nil ||
				(obj["file"] != nil || len(volumes) == 0) && (json.Unmarshal(obj["file"], &file) != nil || !names[file]) {
				fail(w, 400, "every_object_plate_must")
				return nil
			}
			for _, v := range volumes {
				if !names[v.File] {
					fail(w, 400, "every_part_volume_plate")
					return nil
				}
			}
		}
		if err := validatePlatePlacement([]byte(raw), req.Output == "3mf"); err != nil {
			fail(w, 400, "http_invalid", err.Error())
			return nil
		}
		if err := os.WriteFile(filepath.Join(j.Dir, "input", "plate.json"), []byte(raw), 0600); err != nil {
			fail(w, 500, "http_internal", err.Error())
			return nil
		}
		req.Plate = true
	} else if raw := string(spec.ProjectEdits); raw != "" {
		if err := writeProjectEdits(filepath.Join(j.Dir, "input"), req.Files, names, raw); err != nil {
			fail(w, 400, "http_invalid", err.Error())
			return nil
		}
		req.Edits = true
	} else if len(files) != 1 && req.MeshOp != "boolean" && req.MeshOp != "svg" {
		fail(w, 400, "multiple_uploads_require_plate")
		return nil
	}
	if spec.PlateIndex != nil {
		req.PlateIndex = *spec.PlateIndex
		if req.PlateIndex < 1 || req.Plate || req.Orient || len(req.Files) != 1 && !req.Edits || !strings.EqualFold(filepath.Ext(req.Files[0]), ".3mf") {
			fail(w, 400, "plate_index_requires_positive")
			return nil
		}
	}
	if req.Explode && (req.Plate || len(req.Files) != 1 || !strings.EqualFold(filepath.Ext(req.Files[0]), ".3mf") || req.PlateIndex > 0) {
		fail(w, 400, "explode_requires_one_3mf")
		return nil
	}
	if !req.Plate && !req.Explode && strings.EqualFold(filepath.Ext(req.Files[0]), ".3mf") {
		layout, layoutErr := readProjectLayout(filepath.Join(j.Dir, "input", req.Files[0]))
		if layoutErr != nil {
			fail(w, 400, "http_invalid", layoutErr.Error())
			return nil
		}
		if req.PlateIndex > 0 && req.Output != "3mf" {
			if layout.Width <= 0 || layout.Depth <= 0 {
				fail(w, 400, "selected_project_doesnt_define")
				return nil
			}
			for _, plate := range layout.Membership {
				if plate == 0 {
					fail(w, 400, "couldnt_match_every_object")
					return nil
				}
			}
		}
		req.SourcePlates = layout.Plates
		if req.PlateIndex > 0 && !layout.hasPlate(req.PlateIndex) {
			fail(w, 400, "plate_number_doesnt_exist")
			return nil
		}
		if req.Output != "3mf" && len(layout.Plates) > 1 && req.PlateIndex == 0 {
			fail(w, 400, "multi_plate_project_pick")
			return nil
		}
	}
	if instances := spec.ProjectInstances; instances != nil {
		if req.Plate || len(req.Files) != 1 && !req.Edits || !strings.EqualFold(filepath.Ext(req.Files[0]), ".3mf") {
			fail(w, 400, "project_instances_requires_one")
			return nil
		}
		if len(instances) == 0 {
			fail(w, 400, "project_instances_needs_non")
			return nil
		}
		if err := projectTransformsWorkaround(filepath.Join(j.Dir, "input", req.Files[0]), instances); err != nil {
			fail(w, 400, "http_invalid", err.Error())
			return nil
		}
	}
	if raw := string(spec.ProjectSettings); raw != "" {
		if req.Plate || len(req.Files) != 1 && !req.Edits || !strings.EqualFold(filepath.Ext(req.Files[0]), ".3mf") {
			fail(w, 400, "project_settings_requires_one")
			return nil
		}
		settings, err := overrides(raw)
		if err != nil {
			fail(w, 400, "project_settings", err.Error())
			return nil
		}
		if err := patchProjectSettings(filepath.Join(j.Dir, "input", req.Files[0]), settings); err != nil {
			fail(w, 400, "http_invalid", err.Error())
			return nil
		}
		req.ProjectSettings = settings
	}
	if !spec.embeddedProfiles && !req.Plate && strings.EqualFold(filepath.Ext(req.Files[0]), ".3mf") {
		machine := presets.machine
		selected := make([][2]string, 0, len(machine.Config)+len(req.Overrides))
		for key, raw := range machine.Config {
			if resolve.OptionKind(key) == "" || resolve.HiddenSetting(key) {
				continue
			}
			value, err := configValue(key, raw)
			if err != nil {
				fail(w, 500, "invalid_system_printer_setting", key)
				return nil
			}
			selected = append(selected, [2]string{key, value})
		}
		req.Overrides = append(selected, req.Overrides...)
	}
	if req.MeshOp == "svg" {
		want := map[bool]int{true: 2, false: 1}[len(req.TextSurface) > 0]
		if req.Output != "gcode" || req.Plate || len(req.Files) != want || !strings.EqualFold(filepath.Ext(req.Files[0]), ".svg") || want == 2 && !allSTL(req.Files[1:]) {
			fail(w, 400, "svg_takes_svg_use")
			return nil
		}
	} else if want := map[bool]int{true: 2, false: 1}[req.MeshOp == "boolean"]; req.MeshOp != "" && (req.Output != "gcode" || req.Plate || len(req.Files) != want || !allSTL(req.Files) && !(req.MeshOp == "export" && strings.EqualFold(filepath.Ext(req.Files[0]), ".3mf"))) {
		fail(w, 400, "mesh_operation_takes_v", want)
		return nil
	}
	if req.Cut != "" && (req.Output != "gcode" || req.Plate || len(req.Files) != 1 || !strings.EqualFold(filepath.Ext(req.Files[0]), ".stl")) {
		fail(w, 400, "cut_requires_one_stl")
		return nil
	}
	if (req.Arrange || req.WipeTower) && (!req.Plate || req.Output != "gcode") {
		fail(w, 400, "arrange_prime_tower_estimate")
		return nil
	}
	if req.Orient && (req.Output == "3mf" || req.Plate || len(req.Files) != 1 || !strings.EqualFold(filepath.Ext(req.Files[0]), ".stl")) {
		fail(w, 400, "orient_requires_one_stl")
		return nil
	}
	if req.SupportFins && (req.Plate || len(req.Files) != 1 || !strings.EqualFold(filepath.Ext(req.Files[0]), ".stl")) {
		fail(w, 400, "http_invalid", "Support Fins needs a single baked STL without plate JSON.")
		return nil
	}
	if !req.SupportFins && !req.Orient && !req.Arrange && !req.WipeTower && !req.Explode && req.Cut == "" && req.MeshOp == "" && req.Output != "3mf" && !overlayOutput(req.Output) {
		if err := validatePlateBounds(filepath.Join(j.Dir, "input"), req, presets.machine, rawPlate); err != nil {
			var outside outsideBedError
			if errors.As(err, &outside) {
				fail(w, 400, "outside_build_plate", outside.name, outside.extent)
			} else {
				fail(w, 400, "http_invalid", err.Error())
			}
			return nil
		}
	}
	started = s.startJob(w, j, req, presets)
	if started {
		return j
	}
	return nil
}

var calibKinds = map[string]bool{"cornering": true, "flow-rate": true, "input-shaping-freq": true, "input-shaping-damp": true,
	"max-volumetric-speed": true, "pa-line": true, "pa-pattern": true, "pa-tower": true, "retraction": true, "temp-tower": true, "vfa": true,
	"nonplanar-clearance": true, "nonplanar-tilt-flow": true, "nonplanar-curved-top": true, "nonplanar-verifier": true}
var calibHead = regexp.MustCompile(`^[a-z0-9_-]{0,64}$`)
var calibParams = regexp.MustCompile(`^([a-z_]+=[A-Za-z0-9_.;-]*(,[a-z_]+=[A-Za-z0-9_.;-]*)*)?$`)

func (s *Server) startJob(w http.ResponseWriter, j *Job, req JobRequest, presets *jobPresets) bool {
	if problem := s.validateJobMethods(j, req, presets); problem != nil {
		writeJSON(w, 409, problem)
		return false
	}
	if err := s.captureSubmission(j, &req, presets); err != nil {
		fail(w, 500, "couldnt_save_print_settings")
		return false
	}
	j.Request = req
	if err := s.jobs.Start(j); err != nil {
		admissionFailure(w, err)
		return false
	}
	return true
}
func textArgs(spec *SliceSpec) ([]string, error) {
	text := spec.Text
	if strings.TrimSpace(text) == "" || len(text) > 4000 {
		return nil, errors.New("text needs to be 1 to 4000 bytes")
	}
	args := []string{"--text", text}
	if font := spec.Font; font != "" {
		if !fontID.MatchString(font) {
			return nil, errors.New("font needs to be a bundled font ID")
		}
		args = append(args, "--font-name", font)
	}
	number := func(key string, value *float64, lo, hi, def float64) (string, error) {
		v := def
		if value != nil {
			v = *value
		}
		if math.IsNaN(v) || v < lo || v > hi {
			return "", fmt.Errorf("%s needs to be between %g and %g", key, lo, hi)
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	}
	for _, f := range []struct {
		key, flag   string
		value       *float64
		lo, hi, def float64
	}{{"size", "--size", spec.SizeValue, 0.1, 1000, 10}, {"depth", "--depth", spec.DepthValue, 0.01, 1000, 1}, {"line_spacing", "--line-spacing", spec.LineSpacingValue, 0.1, 10, 1}, {"char_gap", "--char-gap", spec.CharGapValue, -100, 100, 0}} {
		v, err := number(f.key, f.value, f.lo, f.hi, f.def)
		if err != nil {
			return nil, err
		}
		args = append(args, f.flag, v)
	}
	if spec.Bold {
		args = append(args, "--bold")
	}
	if spec.Italic {
		args = append(args, "--italic")
	}
	switch align := spec.Align; align {
	case "", "center", "left", "right":
		if align != "" {
			args = append(args, "--align", align)
		}
	default:
		return nil, errors.New("align needs to be left, center, or right")
	}
	return args, nil
}

var vector3 = regexp.MustCompile(`^-?[0-9.]+(e-?[0-9]+)?,-?[0-9.]+(e-?[0-9]+)?,-?[0-9.]+(e-?[0-9]+)?$`)

func surfaceArgs(spec *SliceSpec) ([]string, error) {
	args := []string{}
	for _, f := range []struct{ key, value string }{{"at", spec.At}, {"normal", spec.Normal}, {"up", spec.Up}} {
		k, v := f.key, f.value
		if v == "" && k == "up" {
			continue
		}
		if !vector3.MatchString(v) {
			return nil, fmt.Errorf("%s needs to be x,y,z", k)
		}
		args = append(args, "--"+k, v)
	}
	if spec.Angle != nil {
		a := *spec.Angle
		if math.IsNaN(a) || a < -360 || a > 360 {
			return nil, errors.New("angle needs to be between -360 and 360")
		}
		args = append(args, "--angle", strconv.FormatFloat(a, 'f', -1, 64))
	}
	if spec.Outside {
		args = append(args, "--surface-outside")
	}
	return args, nil
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	destinationKindIngest   = "orca-ingest"
	maxDestinations         = 8
	maxNativeContext        = 64 << 10
	defaultDestinationLimit = 2 * time.Minute
)

var (
	destinationID     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	destinationRemote = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	destinationCode   = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	handoffIDPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	refKeyPattern     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	webURLPattern     = regexp.MustCompile(`^https?://[^\s]+$`)
	sendFilename      = regexp.MustCompile(`^[^/\\\x00-\x1f]+\.(gcode|gcode\.3mf)$`)
)

type destination struct {
	ID, Kind, URL, PublicURL, Token, Label, Collection string
	Printers                                           []string
	Timeout                                            time.Duration
}

func loadDestinations() ([]destination, error) {
	var out []destination
	for _, id := range strings.Split(env("ORCA_WEB_DESTINATIONS", ""), ",") {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if !destinationID.MatchString(id) || slices.ContainsFunc(out, func(d destination) bool { return d.ID == id }) {
			return nil, fmt.Errorf("ORCA_WEB_DESTINATIONS: invalid or repeated destination id %q", id)
		}
		prefix := "ORCA_WEB_DEST_" + strings.ToUpper(strings.ReplaceAll(id, "-", "_")) + "_"
		get := func(name string) string { return strings.TrimSpace(env(prefix+name, "")) }
		d := destination{ID: id, Kind: cmpOr(get("KIND"), destinationKindIngest), URL: get("URL"), Token: get("TOKEN"),
			Label: truncateRunes(cmpOr(get("LABEL"), id), 100), Collection: get("COLLECTION"), Printers: []string{},
			Timeout: envDuration(prefix+"TIMEOUT", defaultDestinationLimit)}
		d.PublicURL = cmpOr(get("PUBLIC_URL"), d.URL)
		if d.Kind != destinationKindIngest {
			return nil, fmt.Errorf("%sKIND: only %s is supported", prefix, destinationKindIngest)
		}
		for name, value := range map[string]*string{"URL": &d.URL, "PUBLIC_URL": &d.PublicURL} {
			u, err := url.Parse(*value)
			if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return nil, fmt.Errorf("%s%s must be a plain http:// or https:// base URL", prefix, name)
			}
			*value = strings.TrimRight(*value, "/")
		}
		for _, glob := range strings.Split(get("PRINTERS"), ",") {
			if glob = strings.TrimSpace(glob); glob != "" {
				d.Printers = append(d.Printers, glob)
			}
		}
		if len(d.Printers) > 16 || slices.ContainsFunc(d.Printers, func(g string) bool { return utf8.RuneCountInString(g) > 255 }) {
			return nil, fmt.Errorf("%sPRINTERS: at most 16 patterns of 255 characters", prefix)
		}
		if d.Timeout <= 0 {
			d.Timeout = defaultDestinationLimit
		}
		out = append(out, d)
	}
	if len(out) > maxDestinations {
		return nil, fmt.Errorf("ORCA_WEB_DESTINATIONS: at most %d destinations", maxDestinations)
	}
	return out, nil
}

func destinationRoute(path string) bool {
	return path == "/api/destinations" || strings.HasPrefix(path, "/api/jobs/") && strings.Contains(path, "/send-to/")
}

type destinationView struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Kind     string   `json:"kind"`
	Actions  []string `json:"actions"`
	Printers []string `json:"primary_for_printers"`
}

type destinationList struct {
	Destinations []destinationView `json:"destinations"`
}

func (s *Server) listDestinations(w http.ResponseWriter, r *http.Request) {
	out := destinationList{Destinations: []destinationView{}}
	for _, d := range s.cfg.Destinations {
		out.Destinations = append(out.Destinations, destinationView{ID: d.ID, Label: d.Label, Kind: d.Kind, Actions: []string{"save", "print"}, Printers: d.Printers})
	}
	writeJSON(w, 200, out)
}

type sendSource struct {
	App   string `json:"app"`
	Label string `json:"label,omitempty"`
	URL   string `json:"url,omitempty"`
}

type destinationSend struct {
	Action         string          `json:"action"`
	HandoffID      string          `json:"handoff_id,omitempty"`
	Ref            json.RawMessage `json:"ref,omitempty"`
	Source         *sendSource     `json:"source,omitempty"`
	Filename       string          `json:"filename,omitempty"`
	ModelName      string          `json:"model_name,omitempty"`
	Collection     string          `json:"collection,omitempty"`
	Tags           []string        `json:"tags,omitempty"`
	RevisionLabel  string          `json:"revision_label,omitempty"`
	RevisionNotes  string          `json:"revision_notes,omitempty"`
	RevisionStatus string          `json:"revision_status,omitempty"`
}

type destinationSent struct {
	Destination  string `json:"destination"`
	RemoteID     string `json:"remote_id"`
	SubmissionID string `json:"submission_id"`
	OpenURL      string `json:"open_url"`
	Duplicate    bool   `json:"duplicate"`
}

func strictObject(raw []byte, allowed ...string) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	for key, value := range fields {
		if !slices.Contains(allowed, key) || string(value) == "null" {
			return nil, false
		}
	}
	return fields, true
}

func parseDestinationSend(raw []byte) (destinationSend, bool) {
	var in destinationSend
	fields, ok := strictObject(raw, "action", "handoff_id", "ref", "source", "filename", "model_name", "collection", "tags", "revision_label", "revision_notes", "revision_status")
	if !ok || json.Unmarshal(raw, &in) != nil {
		return in, false
	}
	has := func(name string) bool { _, ok := fields[name]; return ok }
	within := func(value string, low, high int) bool {
		n := utf8.RuneCountInString(value)
		return n >= low && n <= high
	}
	switch {
	case in.Action != "save" && in.Action != "print",
		has("handoff_id") && !handoffIDPattern.MatchString(in.HandoffID),
		has("ref") && !validRef(in.Ref),
		has("filename") && (!within(in.Filename, 1, 240) || !sendFilename.MatchString(in.Filename)),
		has("model_name") && !within(in.ModelName, 1, 200),
		!within(in.Collection, 0, 255),
		len(in.Tags) > 32,
		slices.ContainsFunc(in.Tags, func(tag string) bool { return !within(tag, 1, 64) || strings.Contains(tag, ",") }),
		!within(in.RevisionLabel, 0, 128),
		!within(in.RevisionNotes, 0, 4096),
		has("revision_status") && !slices.Contains([]string{"known_good", "needs_test", "failed", "archived"}, in.RevisionStatus):
		return in, false
	}
	if has("source") {
		source, ok := strictObject(fields["source"], "app", "label", "url")
		if !ok || !destinationID.MatchString(in.Source.App) ||
			source["label"] != nil && !within(in.Source.Label, 1, 200) ||
			source["url"] != nil && (!within(in.Source.URL, 1, 2048) || !webURLPattern.MatchString(in.Source.URL)) {
			return in, false
		}
	}
	return in, true
}

func validRef(raw json.RawMessage) bool {
	var ref map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&ref) != nil || ref == nil || len(ref) > 16 {
		return false
	}
	for key, value := range ref {
		if !refKeyPattern.MatchString(key) {
			return false
		}
		switch v := value.(type) {
		case bool:
		case string:
			if utf8.RuneCountInString(v) > 256 {
				return false
			}
		case json.Number:
			if _, err := strconv.ParseInt(v.String(), 10, 64); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

type contextSource struct {
	Filename    string `json:"filename,omitempty"`
	ObjectCount int    `json:"object_count,omitempty"`
}

type contextPrinter struct {
	Preset    *string `json:"preset"`
	Model     *string `json:"model"`
	Extruders *int    `json:"extruder_count"`
}

type contextFilament struct {
	Type   *string  `json:"type"`
	Preset *string  `json:"preset"`
	Color  *string  `json:"color"`
	Weight *float64 `json:"weight_g"`
	Length *float64 `json:"length_mm"`
}

type contextStats struct {
	Time   *int64   `json:"estimated_time_s"`
	Weight *float64 `json:"filament_weight_g"`
	Length *float64 `json:"filament_length_mm"`
	Cost   *float64 `json:"filament_cost"`
}

type contextSubmitter struct {
	App       string `json:"app"`
	HandoffID string `json:"handoff_id,omitempty"`
	URL       string `json:"url,omitempty"`
}

type nativeContext struct {
	Version        int               `json:"version"`
	Classification string            `json:"classification"`
	Source         contextSource     `json:"source"`
	Slicer         map[string]string `json:"slicer"`
	Printer        contextPrinter    `json:"printer"`
	Filaments      []contextFilament `json:"filaments"`
	Process        struct {
		Preset *string `json:"preset"`
	} `json:"process"`
	Stats     contextStats     `json:"print_stats"`
	Ref       json.RawMessage  `json:"ref,omitempty"`
	Submitter contextSubmitter `json:"submitter"`
	Action    string           `json:"requested_action"`
}

func truncateRunes(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

func label(value string, limit int) *string {
	if value == "" {
		return nil
	}
	value = truncateRunes(value, limit)
	return &value
}

func quantity(value float64) *float64 {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}

// The receiver's schema only accepts a slug as the claimed sender name.
func submitterApp(d destination) string {
	slug := strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(d.Label), "-"), "-0123456789")
	if slug = strings.TrimRight(truncateRunes(slug, 32), "-"); destinationID.MatchString(slug) {
		return slug
	}
	return d.ID
}

func buildNativeContext(j *Job, d destination, in destinationSend) nativeContext {
	_, version := buildVersion()
	c := nativeContext{Version: 2, Classification: "unknown", Slicer: map[string]string{"name": "PancakeSlicer", "version": truncateRunes(version, 64)},
		Filaments: []contextFilament{}, Ref: in.Ref, Action: in.Action,
		Submitter: contextSubmitter{App: submitterApp(d), HandoffID: in.HandoffID}}
	if in.Source != nil {
		c.Submitter.URL = in.Source.URL
	}
	switch files := j.Request.Files; {
	case len(files) == 1:
		c.Classification, c.Source = "single_object", contextSource{Filename: files[0], ObjectCount: 1}
	case len(files) > 1:
		c.Classification, c.Source = "multi_object", contextSource{ObjectCount: min(len(files), 100000)}
	}
	lib := j.Request.Library
	if lib != nil {
		c.Printer.Preset, c.Process.Preset = label(lib.Printer, 200), label(lib.Print, 200)
	}
	if sub := j.Request.Submission; sub != nil && sub.Profiles.Printer != nil {
		config := sub.Profiles.Printer.Config
		c.Printer.Model = label(firstText(config["printer_model"]), 128)
		if n := len(listText(config["nozzle_diameter"])); n >= 1 && n <= 16 {
			c.Printer.Extruders = &n
		}
	}
	view := j.View()
	result := sliceResult(j, view)
	var record sliceRecord
	if result == nil || json.Unmarshal(view.Slice, &record) != nil {
		return c
	}
	for i, f := range result.Filament[:min(len(result.Filament), 32)] {
		entry := contextFilament{Type: label(f.Type, 64), Weight: quantity(f.G), Length: quantity(f.MM)}
		if id := record.Statistics.Extruders[i].ID; lib != nil && id >= 0 && id < len(lib.Filaments) {
			entry.Preset = label(lib.Filaments[id], 200)
		}
		c.Filaments = append(c.Filaments, entry)
	}
	if seconds, err := strconv.ParseFloat(record.Text["estimated_time_s"], 64); err == nil && quantity(seconds) != nil && seconds < math.MaxInt32 {
		rounded := int64(math.Round(result.TimeS))
		c.Stats.Time = &rounded
	}
	c.Stats.Weight, c.Stats.Length = quantity(record.Statistics.Grams), quantity(record.Statistics.MM)
	return c
}

func submissionID(destination, handoffID, outputSHA string) string {
	sum := sha256.Sum256([]byte(destination + "\n" + cmpOr(handoffID, "-") + "\n" + outputSHA))
	return hex.EncodeToString(sum[:])
}

type destinationFailure struct {
	failure
	UpstreamStatus int    `json:"upstream_status,omitempty"`
	UpstreamCode   string `json:"upstream_code,omitempty"`
}

func failDestination(w http.ResponseWriter, code string, upstreamStatus int, upstreamCode string) {
	status := http.StatusBadGateway
	if code == "destination_timeout" {
		status = http.StatusGatewayTimeout
	}
	writeJSON(w, status, destinationFailure{failure: newFailure(code), UpstreamStatus: upstreamStatus, UpstreamCode: upstreamCode})
}

func outputExpired(w http.ResponseWriter) {
	fail(w, 410, "job_output_expired")
}

func (s *Server) sendToDestination(w http.ResponseWriter, r *http.Request) {
	if id := r.PathValue("id"); s.jobs.Get(id) == nil && s.jobs.Expired(id) {
		outputExpired(w)
		return
	}
	j := s.job(w, r)
	if j == nil {
		return
	}
	i := slices.IndexFunc(s.cfg.Destinations, func(d destination) bool { return d.ID == r.PathValue("destination") })
	if i < 0 {
		fail(w, 404, "destination_not_configured")
		return
	}
	d := s.cfg.Destinations[i]
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	// The server's read deadline would otherwise cancel the request during a slow push.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	in, ok := parseDestinationSend(raw)
	if err != nil || !ok {
		fail(w, 400, "destination_request_invalid")
		return
	}
	if state := j.AwaitFinished(r.Context()); state == StateStale {
		outputExpired(w)
		return
	} else if state != StateDone {
		fail(w, 409, "job_doesnt_have_finished")
		return
	}
	if !previewableRequest(j.Request) || j.curveRefusal() != "" {
		fail(w, 409, "destination_output_unsupported")
		return
	}
	extension := "." + j.Request.Output
	filename := cmpOr(in.Filename, j.DownloadName())
	if !strings.HasSuffix(filename, extension) {
		fail(w, 400, "destination_request_invalid")
		return
	}
	native, err := json.Marshal(buildNativeContext(j, d, in))
	if err != nil || len(native) > maxNativeContext {
		fail(w, 400, "destination_request_invalid")
		return
	}
	output, err := os.Open(j.OutputPath(j.Request.Output))
	if errors.Is(err, fs.ErrNotExist) {
		j.setState(StateStale, "completed output is unavailable; slice again")
		outputExpired(w)
		return
	} else if err != nil {
		fail(w, 500, "http_internal", "Couldn't open the sliced file.")
		return
	}
	defer output.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, output)
	if err == nil {
		_, err = output.Seek(0, io.SeekStart)
	}
	if err != nil {
		fail(w, 500, "http_internal", "Couldn't read the sliced file.")
		return
	}
	submission := submissionID(d.ID, in.HandoffID, hex.EncodeToString(hash.Sum(nil)))

	modelName := in.ModelName
	if modelName == "" && in.Source != nil {
		modelName = in.Source.Label
	}
	modelName = truncateRunes(cmpOr(modelName, strings.TrimSuffix(j.DownloadName(), extension)), 200)

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, field := range [][2]string{
		{"native_context", string(native)}, {"submission_id", submission}, {"model_name", modelName},
		{"collection", cmpOr(in.Collection, d.Collection)}, {"tags", strings.Join(in.Tags, ",")},
		{"revision_label", in.RevisionLabel}, {"revision_notes", in.RevisionNotes}, {"revision_status", in.RevisionStatus},
	} {
		if field[1] != "" {
			_ = form.WriteField(field[0], field[1])
		}
	}
	_, _ = form.CreateFormFile("file", filename)
	head := body.Len()
	_ = form.Close()
	prefix, suffix := body.Bytes()[:head], body.Bytes()[head:]

	ctx, cancel := context.WithTimeout(r.Context(), d.Timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL+"/api/v1/ingest/orca",
		io.MultiReader(bytes.NewReader(prefix), io.LimitReader(output, size), bytes.NewReader(suffix)))
	if err != nil {
		failDestination(w, "destination_unreachable", 0, "")
		return
	}
	request.ContentLength = int64(body.Len()) + size
	request.Header.Set("Content-Type", form.FormDataContentType())
	if d.Token != "" {
		request.Header.Set("Authorization", "Bearer "+d.Token)
	}
	response, err := destinationClient.Do(request)
	var answer []byte
	if err == nil {
		defer response.Body.Close()
		answer, err = io.ReadAll(io.LimitReader(response.Body, 64<<10))
	}
	if err != nil {
		code := "destination_unreachable"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = "destination_timeout"
		}
		failDestination(w, code, 0, "")
		return
	}
	var reply struct {
		JobID     string          `json:"job_id"`
		Duplicate bool            `json:"duplicate"`
		Detail    json.RawMessage `json:"detail"`
	}
	decodeErr := json.Unmarshal(answer, &reply)
	status := response.StatusCode
	if status < 200 || status > 299 {
		var detail string
		if json.Unmarshal(reply.Detail, &detail) != nil || !destinationCode.MatchString(detail) || d.Token != "" && strings.Contains(detail, d.Token) {
			detail = ""
		}
		code := "destination_rejected"
		if (status == 401 || status == 403) && slices.Contains([]string{"not_authenticated", "invalid_api_key", "insufficient_scope"}, detail) {
			code = "destination_auth_failed"
		}
		failDestination(w, code, status, detail)
		return
	}
	if decodeErr != nil || !destinationRemote.MatchString(reply.JobID) || d.Token != "" && strings.Contains(reply.JobID, d.Token) {
		failDestination(w, "destination_rejected", status, "")
		return
	}
	writeJSON(w, 202, destinationSent{Destination: d.ID, RemoteID: reply.JobID, SubmissionID: submission,
		OpenURL: d.PublicURL + "/ingest/" + reply.JobID + "?then=" + in.Action, Duplicate: reply.Duplicate})
}

var destinationClient = &http.Client{
	Transport:     destinationTransport(),
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func destinationTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return transport
}

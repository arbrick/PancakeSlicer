package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	handoffRetention     = 24 * time.Hour
	handoffMarkerAge     = time.Hour
	handoffSweepInterval = 10 * time.Minute
	handoffMaxFiles      = 64
	handoffMaxArchived   = 128
	handoffMaxEntries    = 4096
	handoffMaxAsset      = 512 << 20
	handoffMetaLimit     = 64 << 10
)

var (
	handoffNow   = time.Now
	handoffNewID = func() (string, error) {
		var b [16]byte
		_, err := rand.Read(b[:])
		return hex.EncodeToString(b[:]), err
	}
	handoffIDPattern      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	handoffSlugPattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	handoffRefKeyPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	handoffSourcePattern  = regexp.MustCompile(`^https?://[^\s]+$`)
	handoffOpenPattern    = regexp.MustCompile(`^https?://[^\s]+[?&]handoff=[0-9a-f]{32}$`)
	handoffNamePattern    = regexp.MustCompile(`^[^/\\\x00-\x1f]+\.(stl|3mf|obj|step|stp|amf)$`)
	handoffKeyPattern     = regexp.MustCompile(`^sha256-[0-9a-f]{64}$`)
	handoffSHAPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	handoffDrivePattern   = regexp.MustCompile(`^[A-Za-z]:`)
	handoffUploadSuffixes = []string{".stl", ".3mf", ".obj", ".step", ".stp", ".amf", ".zip"}
	handoffAnyKeyPattern  = regexp.MustCompile(`sha256-[0-9a-f]{64}`)
	errHandoffCorrupt     = errors.New("not a valid handoff record")
)

type HandoffFile struct {
	Name   string `json:"name"`
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type handoffMetaJSON struct{ json.RawMessage }

type HandoffRecord struct {
	ID      string          `json:"id"`
	State   string          `json:"state"`
	Created time.Time       `json:"created"`
	Expires time.Time       `json:"expires"`
	Opened  *time.Time      `json:"opened"`
	OpenURL string          `json:"open_url"`
	Files   []HandoffFile   `json:"files"`
	Meta    handoffMetaJSON `json:"meta"`
}

func (r *HandoffRecord) retained(now time.Time) bool {
	if r.Opened != nil {
		return now.Before(r.Opened.Add(handoffRetention))
	}
	return now.Before(r.Expires.Add(handoffRetention))
}

func (r *HandoffRecord) live(now time.Time) bool {
	return r.retained(now) && (r.Opened != nil || now.Before(r.Expires))
}

type storedHandoff struct {
	HandoffRecord
	Assets []string `json:"assets"`
}

type handoffMarker struct {
	Assets []string `json:"assets"`
}

type handoffError struct {
	status int
	code   string
}

func (e *handoffError) Error() string { return e.code }

func handoffRefusal(status int, code string) error { return &handoffError{status, code} }

func handoffStorageError(err error) error {
	log.Printf("handoff storage: %v", err)
	if storageFull(err) {
		return handoffRefusal(http.StatusInsufficientStorage, "handoff_storage_unavailable")
	}
	return handoffRefusal(http.StatusServiceUnavailable, "handoff_storage_unavailable")
}

func handoffFail(w http.ResponseWriter, err error) {
	var refusal *handoffError
	if errors.As(err, &refusal) {
		fail(w, refusal.status, refusal.code)
		return
	}
	log.Printf("handoff: %v", err)
	fail(w, 500, "http_internal", "Oops! Something went wrong on the server.")
}

func validateHandoffConfig(c Config) error {
	if !c.Handoffs {
		return nil
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil || !handoffSourcePattern.MatchString(c.PublicURL) ||u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.IndexFunc(c.PublicURL, unicode.IsSpace) >= 0 || len(c.PublicURL) > 1900 {
		return errors.New("handoffs need ORCA_WEB_PUBLIC_URL (-public-url) set to the http(s) address browsers use to reach this service")
	}
	if c.HandoffTTL < time.Second || c.MaxHandoffs < 1 || c.HandoffMaxBytes < 1 {
		return errors.New("handoff-ttl, max-handoffs and handoff-max-mb must be positive")
	}
	return nil
}

func handoffPath(p string) bool {
	return p == "/api/handoffs" || strings.HasPrefix(p, "/api/handoffs/")
}

func handoffInvalid(path, rule string) error { return fmt.Errorf("%s: %s", path, rule) }

type handoffCheck func(value any, path string) error

func checkObject(value any, path string, required []string, properties map[string]handoffCheck) error {
	object, ok := value.(map[string]any)
	if !ok {
		return handoffInvalid(path, "type")
	}
	for name := range object {
		if properties[name] == nil {
			return handoffInvalid(path, "additionalProperties")
		}
	}
	for _, name := range required {
		if _, ok := object[name]; !ok {
			return handoffInvalid(path, "required")
		}
	}
	for _, name := range sortedKeys(object) {
		if err := properties[name](object[name], path+"/"+name); err != nil {
			return err
		}
	}
	return nil
}

func checkString(minimum, maximum int, pattern *regexp.Regexp) handoffCheck {
	return func(value any, path string) error {
		text, ok := value.(string)
		switch {
		case !ok:
			return handoffInvalid(path, "type")
		case utf8.RuneCountInString(text) < minimum:
			return handoffInvalid(path, "minLength")
		case maximum > 0 && utf8.RuneCountInString(text) > maximum:
			return handoffInvalid(path, "maxLength")
		case pattern != nil && !pattern.MatchString(text):
			return handoffInvalid(path, "pattern")
		}
		return nil
	}
}

func integerValue(value any) (float64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := number.Float64()
	return f, err == nil && f == math.Trunc(f)
}

func checkInteger(minimum, maximum float64) handoffCheck {
	return func(value any, path string) error {
		n, ok := integerValue(value)
		switch {
		case !ok:
			return handoffInvalid(path, "type")
		case n < minimum:
			return handoffInvalid(path, "minimum")
		case n > maximum:
			return handoffInvalid(path, "maximum")
		}
		return nil
	}
}

func checkBool(value any, path string) error {
	if _, ok := value.(bool); !ok {
		return handoffInvalid(path, "type")
	}
	return nil
}

func decodeHandoffJSON(raw []byte) (any, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, errors.New("not JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	return value, err
}

func checkHandoffRef(value any, path string) error {
	object, ok := value.(map[string]any)
	if !ok {
		return handoffInvalid(path, "type")
	}
	if len(object) > 16 {
		return handoffInvalid(path, "maxProperties")
	}
	for _, name := range sortedKeys(object) {
		if !handoffRefKeyPattern.MatchString(name) {
			return handoffInvalid(path, "propertyNames")
		}
		switch v := object[name].(type) {
		case string:
			if utf8.RuneCountInString(v) > 256 {
				return handoffInvalid(path+"/"+name, "maxLength")
			}
		case bool:
		default:
			if _, ok := integerValue(v); !ok {
				return handoffInvalid(path+"/"+name, "type")
			}
		}
	}
	return nil
}

func checkHandoffMeta(value any, path string) error {
	return checkObject(value, path, []string{"version", "source"}, map[string]handoffCheck{
		"version": func(v any, p string) error {
			if n, ok := integerValue(v); !ok || n != 1 {
				return handoffInvalid(p, "const")
			}
			return nil
		},
		"source": func(v any, p string) error {
			return checkObject(v, p, []string{"app"}, map[string]handoffCheck{
				"app":   checkString(0, 0, handoffSlugPattern),
				"label": checkString(1, 200, nil),
				"url": func(v any, p string) error {
					if err := checkString(0, 2048, handoffSourcePattern)(v, p); err != nil {
						return err
					}
					if strings.IndexFunc(v.(string), unicode.IsSpace) >= 0 {
						return handoffInvalid(p, "pattern")
					}
					return nil
				},
			})
		},
		"ref": checkHandoffRef,
		"import": func(v any, p string) error {
			return checkObject(v, p, nil, map[string]handoffCheck{
				"mode": func(v any, p string) error {
					if v != "ask" && v != "objects" && v != "settings" {
						return handoffInvalid(p, "enum")
					}
					return nil
				},
				"printer":     checkString(1, 255, nil),
				"process":     checkString(1, 255, nil),
				"new_project": checkBool,
			})
		},
		"return": func(v any, p string) error {
			return checkObject(v, p, []string{"destination"}, map[string]handoffCheck{"destination": checkString(0, 0, handoffSlugPattern)})
		},
		"actor": func(v any, p string) error {
			return checkObject(v, p, nil, map[string]handoffCheck{"user_hint": checkString(0, 200, nil)})
		},
		"expires_in": checkInteger(60, 86400),
	})
}

func validateHandoffMeta(raw []byte) error {
	value, err := decodeHandoffJSON(raw)
	if err != nil {
		return err
	}
	return checkHandoffMeta(value, "")
}

func validateHandoffRecord(raw []byte) error {
	value, err := decodeHandoffJSON(raw)
	if err != nil {
		return err
	}
	var created, expires time.Time
	timestamp := func(into *time.Time) handoffCheck {
		return func(v any, p string) error {
			text, ok := v.(string)
			if !ok {
				return handoffInvalid(p, "type")
			}
			parsed, err := time.Parse(time.RFC3339, text)
			if err != nil {
				return handoffInvalid(p, "format")
			}
			*into = parsed
			return nil
		}
	}
	var opened time.Time
	object, _ := value.(map[string]any)
	err = checkObject(value, "", []string{"id", "state", "created", "expires", "open_url", "files", "meta"}, map[string]handoffCheck{
		"id": checkString(0, 0, handoffIDPattern),
		"state": func(v any, p string) error {
			if v != "pending" && v != "opened" {
				return handoffInvalid(p, "enum")
			}
			return nil
		},
		"created": timestamp(&created),
		"expires": timestamp(&expires),
		"opened": func(v any, p string) error {
			if object["state"] == "opened" {
				return timestamp(&opened)(v, p)
			}
			if v != nil {
				return handoffInvalid(p, "type")
			}
			return nil
		},
		"open_url": checkString(0, 2048, handoffOpenPattern),
		"files": func(v any, p string) error {
			files, ok := v.([]any)
			switch {
			case !ok:
				return handoffInvalid(p, "type")
			case len(files) < 1:
				return handoffInvalid(p, "minItems")
			case len(files) > handoffMaxFiles:
				return handoffInvalid(p, "maxItems")
			}
			for i, file := range files {
				if err := checkObject(file, fmt.Sprintf("%s/%d", p, i), []string{"name", "key", "sha256", "bytes"}, map[string]handoffCheck{
					"name":   checkString(0, 255, handoffNamePattern),
					"key":    checkString(0, 0, handoffKeyPattern),
					"sha256": checkString(0, 0, handoffSHAPattern),
					"bytes":  checkInteger(1, math.MaxInt64),
				}); err != nil {
					return err
				}
			}
			return nil
		},
		"meta": checkHandoffMeta,
	})
	if err != nil {
		return err
	}
	if object["state"] == "opened" && object["opened"] == nil {
		return handoffInvalid("/opened", "type")
	}
	if !expires.After(created) {
		return errors.New("expires must be after created")
	}
	for _, file := range object["files"].([]any) {
		entry := file.(map[string]any)
		if entry["key"] != "sha256-"+entry["sha256"].(string) {
			return errors.New("file key must equal sha256-<sha256>")
		}
	}
	if !strings.HasSuffix(object["open_url"].(string), "handoff="+object["id"].(string)) {
		return errors.New("open_url must end with handoff=<id>")
	}
	return nil
}

type handoffStore struct {
	mu        sync.Mutex
	dir       string
	workspace *workspaceStore
}

func (h *handoffStore) recordPath(id string) string { return filepath.Join(h.dir, id+".json") }
func (h *handoffStore) markerPath(id string) string {
	return filepath.Join(h.dir, "pending", id+".json")
}

func handoffIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, entry := range entries {
		if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok && !entry.IsDir() && handoffIDPattern.MatchString(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (h *handoffStore) read(id string) (*storedHandoff, error) {
	raw, err := os.ReadFile(h.recordPath(id))
	if err != nil {
		return nil, err
	}
	var record storedHandoff
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("handoff %s: %w: %v", id, errHandoffCorrupt, err)
	}
	public, err := json.Marshal(record.HandoffRecord)
	if err == nil {
		err = validateHandoffRecord(public)
	}
	if err != nil || record.ID != id {
		return nil, fmt.Errorf("handoff %s: %w: %v", id, errHandoffCorrupt, err)
	}
	return &record, nil
}

func (h *handoffStore) records() ([]*storedHandoff, []string, error) {
	ids, err := handoffIDs(h.dir)
	if err != nil {
		return nil, nil, err
	}
	records := make([]*storedHandoff, 0, len(ids))
	pinned := []string{}
	for _, id := range ids {
		record, err := h.read(id)
		if errors.Is(err, errHandoffCorrupt) {
			log.Printf("skipping %v", err)
			raw, err := os.ReadFile(h.recordPath(id))
			if err != nil {
				return nil, nil, err
			}
			pinned = append(pinned, handoffAnyKeyPattern.FindAllString(string(raw), -1)...)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		records = append(records, record)
	}
	return records, pinned, nil
}

func writeHandoffJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return durableWrite(path, raw)
}

func (h *handoffStore) release(candidates []string, keep map[string]bool) error {
	candidates = slices.DeleteFunc(slices.Clone(candidates), func(key string) bool { return keep[key] })
	if len(candidates) == 0 {
		return nil
	}
	st := h.workspace
	st.mu.Lock()
	defer st.mu.Unlock()
	data, err := st.read()
	if err != nil {
		return err
	}
	versions, err := filepath.Glob(filepath.Join(st.root, "versions", "*", "records", "*.json"))
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for _, name := range versions {
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		for _, key := range candidates {
			if bytes.Contains(raw, []byte(key)) {
				used[key] = true
			}
		}
	}
	for _, key := range candidates {
		if used[key] || workspaceHasReference(data, key) {
			continue
		}
		if err := os.Remove(st.assetPath(key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (h *handoffStore) sweepLocked(drop string) error {
	records, pinned, err := h.records()
	if err != nil {
		return err
	}
	now := handoffNow()
	keep, present := map[string]bool{}, map[string]bool{}
	for _, key := range pinned {
		keep[key] = true
	}
	candidates, remove := []string{}, []string{}
	for _, record := range records {
		present[record.ID] = true
		if record.ID != drop && record.retained(now) {
			for _, file := range record.Files {
				keep[file.Key] = true
			}
			continue
		}
		candidates = append(candidates, record.Assets...)
		remove = append(remove, h.recordPath(record.ID))
	}
	markers, err := handoffIDs(filepath.Join(h.dir, "pending"))
	if err != nil {
		return err
	}
	for _, id := range markers {
		name := h.markerPath(id)
		if present[id] {
			remove = append(remove, name)
			continue
		}
		info, err := os.Stat(name)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		var marker handoffMarker
		if err := json.Unmarshal(raw, &marker); err != nil {
			log.Printf("handoff marker %s: %v", id, err)
		}
		if now.Sub(info.ModTime()) <= handoffMarkerAge {
			for _, key := range marker.Assets {
				keep[key] = true
			}
			continue
		}
		candidates = append(candidates, marker.Assets...)
		remove = append(remove, name)
	}
	if err := h.release(candidates, keep); err != nil {
		return err
	}
	for _, name := range remove {
		if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (h *handoffStore) sweep() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.sweepLocked(""); err != nil {
		log.Printf("handoff sweep: %v", err)
	}
}

func (s *Server) handoffRoutes(mux *http.ServeMux, stop <-chan struct{}) {
	if !s.cfg.Handoffs {
		return
	}
	s.handoffs = &handoffStore{dir: filepath.Join(s.cfg.DataDir, "handoffs"), workspace: s.workspace}
	s.handoffs.sweep()
	go func() {
		ticker := time.NewTicker(handoffSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				s.handoffs.sweep()
			}
		}
	}()
	mux.HandleFunc("POST /api/handoffs", s.createHandoff)
	mux.HandleFunc("GET /api/handoffs/{id}", s.getHandoff)
	mux.HandleFunc("DELETE /api/handoffs/{id}", s.deleteHandoff)
	mux.HandleFunc("POST /api/handoffs/{id}/opened", s.openHandoff)
}

func (s *Server) lookupHandoff(id string) (*storedHandoff, error) {
	missing := handoffRefusal(404, "handoff_not_found")
	if !handoffIDPattern.MatchString(id) {
		return nil, missing
	}
	record, err := s.handoffs.read(id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	if !record.retained(handoffNow()) {
		return nil, missing
	}
	return record, nil
}

func writeHandoff(w http.ResponseWriter, status int, record HandoffRecord) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, record)
}

func (s *Server) getHandoff(w http.ResponseWriter, r *http.Request) {
	s.handoffs.mu.Lock()
	record, err := s.lookupHandoff(r.PathValue("id"))
	s.handoffs.mu.Unlock()
	if err == nil && !record.live(handoffNow()) {
		err = handoffRefusal(410, "handoff_expired")
	}
	if err != nil {
		handoffFail(w, err)
		return
	}
	writeHandoff(w, 200, record.HandoffRecord)
}

func (s *Server) openHandoff(w http.ResponseWriter, r *http.Request) {
	s.handoffs.mu.Lock()
	record, err := func() (*storedHandoff, error) {
		record, err := s.lookupHandoff(r.PathValue("id"))
		if err != nil || record.Opened != nil {
			return record, err
		}
		now := handoffNow().UTC().Truncate(time.Second)
		if !record.live(handoffNow()) {
			return nil, handoffRefusal(410, "handoff_expired")
		}
		record.State, record.Opened = "opened", &now
		if err := writeHandoffJSON(s.handoffs.recordPath(record.ID), record); err != nil {
			return nil, handoffStorageError(err)
		}
		return record, nil
	}()
	s.handoffs.mu.Unlock()
	if err != nil {
		handoffFail(w, err)
		return
	}
	writeHandoff(w, 200, record.HandoffRecord)
}

func (s *Server) deleteHandoff(w http.ResponseWriter, r *http.Request) {
	s.handoffs.mu.Lock()
	record, err := s.lookupHandoff(r.PathValue("id"))
	if err == nil {
		if sweepErr := s.handoffs.sweepLocked(record.ID); sweepErr != nil {
			err = handoffStorageError(sweepErr)
		}
	}
	s.handoffs.mu.Unlock()
	if err != nil {
		handoffFail(w, err)
		return
	}
	w.WriteHeader(204)
}

type handoffUpload struct {
	meta  []byte
	files []*multipart.FileHeader
}

func (s *Server) readHandoffUpload(w http.ResponseWriter, r *http.Request) (handoffUpload, error) {
	var upload handoffUpload
	tooLarge := handoffRefusal(413, "handoff_too_large")
	if r.ContentLength > s.cfg.MaxUploadSize {
		return upload, tooLarge
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadSize)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var limit *http.MaxBytesError
		var file *fs.PathError
		switch {
		case errors.As(err, &limit) || errors.Is(err, multipart.ErrMessageTooLarge):
			return upload, tooLarge
		case errors.As(err, &file):
			return upload, handoffStorageError(err)
		case errors.Is(err, http.ErrNotMultipart):
			return upload, handoffRefusal(400, "handoff_meta_missing")
		}
		return upload, handoffRefusal(400, "handoff_meta_invalid")
	}
	form := r.MultipartForm
	switch {
	case len(form.Value["meta"]) > 0:
		upload.meta = []byte(form.Value["meta"][0])
	case len(form.File["meta"]) > 0:
		part, err := form.File["meta"][0].Open()
		if err != nil {
			return upload, handoffStorageError(err)
		}
		defer part.Close()
		if upload.meta, err = io.ReadAll(io.LimitReader(part, handoffMetaLimit+1)); err != nil {
			return upload, handoffStorageError(err)
		}
	default:
		return upload, handoffRefusal(400, "handoff_meta_missing")
	}
	if len(upload.meta) > handoffMetaLimit || validateHandoffMeta(upload.meta) != nil {
		return upload, handoffRefusal(400, "handoff_meta_invalid")
	}
	upload.files = append(append(upload.files, form.File["file"]...), form.File["file[]"]...)
	if len(upload.files) == 0 {
		return upload, handoffRefusal(400, "handoff_files_missing")
	}
	for _, file := range upload.files {
		if !slices.Contains(handoffUploadSuffixes, strings.ToLower(path.Ext(file.Filename))) {
			return upload, handoffRefusal(400, "handoff_file_unsupported")
		}
	}
	return upload, nil
}

type handoffModel struct {
	name string
	data []byte
}

func zipHolds3MF(z *zip.Reader) bool {
	types, model := false, false
	for _, f := range z.File {
		types = types || strings.EqualFold(f.Name, "[Content_Types].xml")
		model = model || strings.HasSuffix(strings.ToLower(f.Name), ".model")
	}
	return types && model
}

func isZip(data []byte) bool { return bytes.HasPrefix(data, []byte{'P', 'K', 3, 4}) }

func unsafeEntry(f *zip.File) bool {
	name := strings.ReplaceAll(f.Name, "\\", "/")
	return f.Mode()&fs.ModeSymlink != 0 || strings.HasPrefix(name, "/") || handoffDrivePattern.MatchString(name) ||
		slices.Contains(strings.Split(name, "/"), "..")
}

func expandHandoffZip(data []byte, name string, remaining *uint64) ([]handoffModel, error) {
	unsafe := handoffRefusal(422, "handoff_archive_unsafe")
	empty := handoffRefusal(422, "handoff_no_models")
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if errors.Is(err, zip.ErrInsecurePath) {
		return nil, unsafe
	}
	if err != nil {
		return nil, empty
	}
	if len(z.File) > handoffMaxEntries {
		return nil, unsafe
	}
	var total uint64
	for _, f := range z.File {
		if unsafeEntry(f) || f.UncompressedSize64 > *remaining-total {
			return nil, unsafe
		}
		total += f.UncompressedSize64
	}
	if zipHolds3MF(z) {
		return []handoffModel{{name, data}}, nil
	}
	*remaining -= total
	models := []handoffModel{}
	for _, f := range z.File {
		lower := strings.ToLower(f.Name)
		if strings.HasSuffix(lower, ".zip") {
			return nil, unsafe
		}
		if !urlModelExt.MatchString(lower) || strings.HasPrefix(f.Name, "__MACOSX/") || f.FileInfo().IsDir() {
			continue
		}
		if len(models) >= handoffMaxArchived {
			return nil, unsafe
		}
		reader, err := f.Open()
		if err != nil {
			return nil, empty
		}
		entry, err := io.ReadAll(io.LimitReader(reader, int64(f.UncompressedSize64)+1))
		reader.Close()
		if err != nil {
			return nil, empty
		}
		if isZip(entry) {
			inner, err := zip.NewReader(bytes.NewReader(entry), int64(len(entry)))
			if err != nil || !zipHolds3MF(inner) {
				return nil, unsafe
			}
		}
		models = append(models, handoffModel{path.Base(strings.ReplaceAll(f.Name, "\\", "/")), entry})
	}
	return models, nil
}

func expandHandoffUpload(files []*multipart.FileHeader, remaining *uint64) ([]handoffModel, error) {
	models := []handoffModel{}
	for _, header := range files {
		part, err := header.Open()
		if err != nil {
			return nil, handoffStorageError(err)
		}
		data, err := io.ReadAll(part)
		part.Close()
		if err != nil {
			return nil, handoffStorageError(err)
		}
		if strings.EqualFold(path.Ext(header.Filename), ".zip") && isZip(data) {
			entries, err := expandHandoffZip(data, header.Filename, remaining)
			if err != nil {
				return nil, err
			}
			models = append(models, entries...)
		} else {
			models = append(models, handoffModel{header.Filename, data})
		}
		if len(models) > handoffMaxFiles {
			return nil, handoffRefusal(400, "handoff_too_many_files")
		}
	}
	if len(models) == 0 {
		return nil, handoffRefusal(422, "handoff_no_models")
	}
	for _, model := range models {
		if len(model.data) > handoffMaxAsset {
			return nil, handoffRefusal(413, "handoff_too_large")
		}
		if !isZip(model.data) && urlModelKind(model.data) == "" {
			return nil, handoffRefusal(422, "handoff_no_models")
		}
	}
	return models, nil
}

func handoffName(name string, used map[string]bool) string {
	name = path.Base(strings.ReplaceAll(strings.ToValidUTF8(name, "_"), "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' {
			return -1
		}
		return r
	}, name)
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	ext = strings.ToLower(ext)
	if stem == "" {
		stem = "model"
	}
	for len(stem) > 200 {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	candidate := stem + ext
	for n := 2; used[strings.ToLower(candidate)]; n++ {
		candidate = fmt.Sprintf("%s-%d%s", stem, n, ext)
	}
	used[strings.ToLower(candidate)] = true
	return candidate
}

func handoffAssetError(err error) error {
	var failure *urlImportError
	switch {
	case !errors.As(err, &failure) || failure.status == 422:
		return handoffRefusal(422, "handoff_no_models")
	case failure.status == 413:
		return handoffRefusal(422, "handoff_archive_unsafe")
	case failure.status == 507:
		return handoffRefusal(507, "handoff_storage_unavailable")
	}
	return handoffRefusal(503, "handoff_storage_unavailable")
}

func (s *Server) createHandoff(w http.ResponseWriter, r *http.Request) {
	upload, err := s.readHandoffUpload(w, r)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if err != nil {
		handoffFail(w, err)
		return
	}
	record, err := s.storeHandoff(r.Context(), upload)
	if err != nil {
		handoffFail(w, err)
		return
	}
	location := "/api/handoffs/" + record.ID
	if versionedResponse(w) {
		location = apiBase(r) + "/handoffs/" + record.ID
	}
	w.Header().Set("Location", location)
	writeHandoff(w, 201, record)
}

func (s *Server) storeHandoff(ctx context.Context, upload handoffUpload) (HandoffRecord, error) {
	var none HandoffRecord
	h := s.handoffs
	h.mu.Lock()
	defer h.mu.Unlock()
	records, pinned, err := h.records()
	if err != nil {
		return none, handoffStorageError(err)
	}
	now := handoffNow()
	live, total := 0, int64(0)
	counted, owned := map[string]bool{}, map[string]bool{}
	for _, record := range records {
		for _, key := range record.Assets {
			owned[key] = true
		}
		if !record.live(now) {
			continue
		}
		live++
		for _, file := range record.Files {
			if !counted[file.Key] {
				counted[file.Key] = true
				total += file.Bytes
			}
		}
	}
	if live >= s.cfg.MaxHandoffs {
		return none, handoffRefusal(429, "handoff_limit_reached")
	}
	remaining := uint64(urlImportLimit)
	models, err := expandHandoffUpload(upload.files, &remaining)
	if err != nil {
		return none, err
	}
	assets := []string{}
	for _, model := range models {
		sum := sha256.Sum256(model.data)
		key := "sha256-" + hex.EncodeToString(sum[:])
		if !counted[key] {
			counted[key] = true
			total += int64(len(model.data))
		}
		if slices.Contains(assets, key) {
			continue
		}
		_, err := os.Stat(s.workspace.assetPath(key))
		if errors.Is(err, fs.ErrNotExist) || err == nil && owned[key] {
			assets = append(assets, key)
		} else if err != nil {
			return none, handoffStorageError(err)
		}
	}
	if total > s.cfg.HandoffMaxBytes {
		return none, handoffRefusal(429, "handoff_quota_exceeded")
	}
	id, err := handoffNewID()
	if err != nil {
		return none, err
	}
	if err := writeHandoffJSON(h.markerPath(id), handoffMarker{Assets: assets}); err != nil {
		return none, handoffStorageError(err)
	}
	record, err := s.writeHandoffRecord(ctx, id, upload.meta, models, assets, &remaining)
	if err != nil {
		keep := map[string]bool{}
		for _, key := range pinned {
			keep[key] = true
		}
		for _, other := range records {
			for _, file := range other.Files {
				keep[file.Key] = true
			}
		}
		if releaseErr := h.release(assets, keep); releaseErr != nil {
			log.Printf("handoff cleanup: %v", releaseErr)
			return none, err
		}
	}
	if removeErr := os.Remove(h.markerPath(id)); removeErr != nil {
		log.Printf("handoff marker: %v", removeErr)
	}
	return record, err
}

func (s *Server) writeHandoffRecord(ctx context.Context, id string, meta []byte, models []handoffModel, assets []string, remaining *uint64) (HandoffRecord, error) {
	var none HandoffRecord
	files := []HandoffFile{}
	used := map[string]bool{}
	for _, model := range models {
		stored, err := s.urlReadModels(ctx, model.data, model.name, false, remaining)
		if err != nil {
			return none, handoffAssetError(err)
		}
		for _, f := range stored {
			files = append(files, HandoffFile{Name: handoffName(f.Name, used), Key: f.Key, SHA256: f.SHA256, Bytes: f.Size})
		}
	}
	var options struct {
		ExpiresIn float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(meta, &options); err != nil {
		return none, err
	}
	ttl := s.cfg.HandoffTTL
	if options.ExpiresIn > 0 {
		ttl = time.Duration(options.ExpiresIn) * time.Second
	}
	created := handoffNow().UTC().Truncate(time.Second)
	record := HandoffRecord{ID: id, State: "pending", Created: created, Expires: created.Add(ttl),
		OpenURL: strings.TrimRight(s.cfg.PublicURL, "/") + "/?handoff=" + id, Files: files, Meta: handoffMetaJSON{meta}}
	if err := writeHandoffJSON(s.handoffs.recordPath(id), storedHandoff{record, assets}); err != nil {
		return none, handoffStorageError(err)
	}
	return record, nil
}

func handoffMetaSchema() map[string]any {
	text := func(max int) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": max}
	}
	slug := map[string]any{"type": "string", "pattern": handoffSlugPattern.String()}
	closed := func(required []string, properties map[string]any) map[string]any {
		out := map[string]any{"type": "object", "additionalProperties": false, "properties": properties}
		if len(required) > 0 {
			out["required"] = required
		}
		return out
	}
	return closed([]string{"version", "source"}, map[string]any{
		"version": map[string]any{"const": 1},
		"source": closed([]string{"app"}, map[string]any{"app": slug, "label": text(200),
			"url": map[string]any{"type": "string", "pattern": handoffSourcePattern.String(), "maxLength": 2048}}),
		"ref": map[string]any{"type": "object", "maxProperties": 16, "propertyNames": map[string]any{"pattern": handoffRefKeyPattern.String()},
			"additionalProperties": map[string]any{"type": []string{"string", "integer", "boolean"}, "maxLength": 256}},
		"import": closed(nil, map[string]any{"mode": map[string]any{"enum": []string{"ask", "objects", "settings"}},
			"printer": text(255), "process": text(255), "new_project": map[string]any{"type": "boolean"}}),
		"return":     closed([]string{"destination"}, map[string]any{"destination": slug}),
		"actor":      closed(nil, map[string]any{"user_hint": map[string]any{"type": "string", "maxLength": 200}}),
		"expires_in": map[string]any{"type": "integer", "minimum": 60, "maximum": 86400},
	})
}

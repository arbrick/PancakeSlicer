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
	"log"
	"math"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OrcaSlicer/OrcaSlicer/server/resolve"
)

type Server struct {
	cfg           Config
	tokens        *tokenStore
	compatJobs    sync.Map
	jobs          *JobManager
	catalog       *resolve.Catalog
	library       *libraryStore
	workspace     *workspaceStore
	sends         *SendManager
	blobs         *blobStore
	fontsOnce     sync.Once
	fonts         []byte
	fontsErr      error
	filamentSlots *filamentSlotStore
	userHeadsMu   sync.Mutex
	handoffs      *handoffStore
}

func NewServer(c Config, jobs *JobManager, catalog *resolve.Catalog) http.Handler {
	s := &Server{cfg: c, jobs: jobs, catalog: catalog, library: &libraryStore{dir: c.DataDir}, sends: NewSendManager(c.PrinterStore), filamentSlots: newFilamentSlotStore(filepath.Join(c.DataDir, "printers"))}
	s.sends.toolheadFilament = c.ToolheadFilament
	var err error
	s.tokens, err = newTokenStore(c.DataDir)
	if err == nil && c.BearerToken != "" {
		if os.Getenv("ORCA_DESKTOP_READY_NONCE") != "" || c.LocalRun {
			s.tokens.addEphemeral("local service", c.BearerToken, []string{"admin"})
		} else {
			s.tokens.addConfigured(c.BearerToken)
		}
	}
	if err != nil {
		log.Printf("token store: %v", err)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fail(w, 503, "http_internal", "Token storage is unavailable.")
		})
	}
	s.library.swap, s.library.catalog = catalog.Swap, catalog
	s.library.extruders = func(variant string) int {
		if v := catalog.VariantByID(variant); v != nil {
			return v.Extruders
		}
		return 1
	}
	s.library.toolheads = func(vendor, model string, nozzle float64) int {
		return s.library.extruders(catalog.Variant(model, nozzle))
	}
	if _, err := os.Stat(filepath.Join(c.DataDir, libraryFile)); err == nil {
		if _, err := s.libraryDocument(); err != nil {
			log.Printf("profile library: %v", err)
		}
		s.library.reportLoad()
	}
	s.reconcileStoredConnections("startup")
	desktopReadyNonce := os.Getenv("ORCA_DESKTOP_READY_NONCE")
	healthProbe := jobs.cfg.NativeHealth
	mux := http.NewServeMux()
	workspace := &workspaceStore{root: filepath.Join(c.DataDir, "workspace")}
	workspace.register(mux)
	s.workspace = workspace
	s.versionRoutes(mux)
	s.blobs = &blobStore{root: filepath.Join(c.DataDir, "blobs"), limit: blobCacheBytes}
	s.blobs.register(mux, c.MaxUploadSize)
	s.tokenRoutes(mux)
	s.v1Routes(mux)
	s.inspectRoutes(mux)
	mux.Handle(compatPrefix, s.compatHandler())
	mux.HandleFunc("POST /api/imports/url", s.importFromURL)
	s.handoffRoutes(mux, jobs.stop)
	mux.HandleFunc("GET /api/healthz", func(w http.ResponseWriter, r *http.Request) {
		q, n := jobs.Counts()
		health := healthProbe.snapshot(c.Tool)
		if desktopReadyNonce != "" {
			health["desktop_ready_nonce"] = desktopReadyNonce
			w.Header().Set("Cache-Control", "no-store")
		}
		health["status"], health["queued"], health["running"] = "ok", q, n
		w.Header().Set("Cache-Control", "no-store")
		health["access_required"] = s.tokens.required() && s.tokens.identify(r) == nil
		health["library_schema"] = schemas.Library
		health["workspace_schema"] = schemas.Workspace
		health["server_revision"] = buildAbout(c).Revision
		health["max_concurrency"], health["max_queue"] = jobs.cfg.MaxJobs, jobs.cfg.MaxQueue
		if jobResultStats != nil {
			health["result_cache"] = jobResultStats(jobs)
		}
		writeJSON(w, 200, health)
	})
	mux.HandleFunc("GET /api/source", s.source)
	mux.HandleFunc("GET /api/about", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, buildAbout(c))
	})
	mux.HandleFunc("POST /api/access", s.saveAccess)
	mux.HandleFunc("DELETE /api/access", s.forgetAccess)
	mux.HandleFunc("POST /api/jobs", s.createJob)
	mux.HandleFunc("POST /api/patch-preview", s.createJob)
	mux.HandleFunc("POST /api/top-surfaces", s.topSurfaces)
	mux.HandleFunc("POST /api/top-surfaces/plan", s.createJob)
	mux.HandleFunc("GET /api/jobs/{id}", s.getJob)
	mux.HandleFunc("DELETE /api/jobs/{id}", s.deleteJob)
	mux.HandleFunc("GET /api/jobs/{id}/events", s.events)
	mux.HandleFunc("GET /api/jobs/{id}/transitions", s.jobTransitions)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.cancelJob)
	mux.HandleFunc("POST /api/jobs/{id}/retry", s.retryJob)
	mux.HandleFunc("GET /api/jobs/{id}/download", s.download)
	mux.HandleFunc("GET /api/jobs/{id}/moves", s.moves)
	mux.HandleFunc("GET /api/jobs/{id}/gcode-lines", s.gcodeLines)
	mux.HandleFunc("GET /api/jobs/{id}/bambu-mapping", s.bambuJobMapping)
	mux.HandleFunc("GET /api/jobs/{id}/surface-grid", s.surfaceGrid)
	mux.HandleFunc("GET /api/jobs/{id}/exploded/{name}", s.exploded)
	mux.HandleFunc("POST /api/jobs/{id}/send", s.sendJob)
	mux.HandleFunc("GET /api/jobs/{id}/send", s.getSend)
	mux.HandleFunc("GET /api/jobs/{id}/send/plan", s.getSendPlan)
	mux.HandleFunc("GET /api/destinations", s.listDestinations)
	mux.HandleFunc("POST /api/jobs/{id}/send-to/{destination}", s.sendToDestination)
	mux.HandleFunc("POST /api/jobs/{id}/send/cancel", s.cancelSend)
	mux.HandleFunc("GET /api/printer-connections", s.listConnections)
	mux.HandleFunc("GET /api/events", s.liveEvents)
	mux.HandleFunc("GET /api/printer-connections/{printer}/camera", s.printerCameras)
	mux.HandleFunc("GET /api/printer-connections/{printer}/job-thumbnail", s.printerJobThumbnail)
	mux.HandleFunc("GET /api/printer-connections/{printer}/camera/{camera}", s.printerCamera)
	mux.HandleFunc("POST /api/printer-connections/test", s.testConnection)
	mux.HandleFunc("POST /api/printer-connections/discover", s.discoverPrinters)
	mux.HandleFunc("PUT /api/printer-connections/{printer}", s.putConnection)
	mux.HandleFunc("DELETE /api/printer-connections/{printer}", s.deleteConnection)
	mux.HandleFunc("POST /api/printer-connections/{printer}/adopt", s.adoptConnection)
	mux.HandleFunc("POST /api/printer-connections/{printer}/legacy", s.importLegacyConnection)
	mux.HandleFunc("POST /api/printer-connections/{printer}/ams", s.amsConnection)
	mux.HandleFunc("POST /api/printer-connections/{printer}/tray", s.setTray)
	mux.HandleFunc("POST /api/printer-connections/{printer}/control", s.controlConnection)
	mux.HandleFunc("POST /api/printer-connections/{printer}/files", s.sendFile)
	mux.HandleFunc("POST /api/printer-connections/{printer}/device", s.deviceControl)
	mux.HandleFunc("GET /api/printer-sends", s.listSends)
	s.printerSlotRoutes(mux)
	s.catalogRoutes(mux)
	s.updateRoutes(mux)
	s.libraryRoutes(mux)
	s.libraryIORoutes(mux)
	mux.HandleFunc("POST /api/resolve", s.postResolve)
	registerOptions(mux, c.Options, s.catalog, devResetEnabled())
	if devResetEnabled() {
		mux.HandleFunc("POST /api/dev/reset", s.devReset)
	}
	mux.HandleFunc("GET /api/handy-models/{name}", s.handyModel)
	mux.HandleFunc("GET /api/emboss-fonts", s.embossFonts)
	mux.HandleFunc("GET /api/user-heads", s.listUserHeads)
	mux.HandleFunc("POST /api/user-heads", s.saveUserHead)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { fail(w, 404, "unknown_api_endpoint") })
	mux.HandleFunc("GET /api/boot", s.getBoot)
	mux.HandleFunc("POST /api/slot-offer", s.postSlotOffer)
	mux.Handle("/", spaFiles(c.StaticDir, c.Resources, s.indexPage))
	if c.Metrics {
		mux.HandleFunc("GET /metrics", s.metrics)
	}
	return underBasePath(c.BasePath, gzipJSON(s.middleware(revalidate(mux))))
}

func underBasePath(base string, next http.Handler) http.Handler {
	base = "/" + strings.Trim(base, "/")
	if base == "/" {
		return next
	}
	strip := http.StripPrefix(base, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == base:
			target := base + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
		case strings.HasPrefix(r.URL.Path, base+"/"):
			strip.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), cookiePathKey{}, base+"/")))
		default:
			next.ServeHTTP(w, r)
		}
	})
}

type cookiePathKey struct{}

func requestCookiePath(r *http.Request) string {
	if p, _ := r.Context().Value(cookiePathKey{}).(string); p != "" {
		return p
	}
	return "/"
}

func pageBase(p string) string {
	clean := path.Clean("/" + p)
	if strings.HasSuffix(p, "/") && clean != "/" {
		clean += "/"
	}
	if depth := strings.Count(clean, "/") - 1; depth > 0 {
		return strings.Repeat("../", depth)
	}
	return "./"
}

func (s *Server) indexPage(r *http.Request, page []byte) []byte {
	if script := s.bootScript(r); script != nil {
		page = withBoot(page, script)
	}
	return bytes.Replace(page, []byte("<head>"), []byte(`<head><base href="`+pageBase(r.URL.EscapedPath())+`">`), 1)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	if status >= 400 && versionedResponse(w) {
		writeProblem(w, status, value)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func presetDisplayName(name string) string {
	return path.Base(strings.ReplaceAll(name, "\\", "/"))
}

const uploadIdleTimeout = 10 * time.Second
const uploadProgressBytes = 64 << 10

type uploadBody struct {
	io.ReadCloser
	controller   *http.ResponseController
	rate         int64
	pending      int
	rateDeadline time.Time
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.pending += n
	if b.pending >= uploadProgressBytes {
		b.rateDeadline = b.rateDeadline.Add(time.Duration(float64(b.pending) / float64(b.rate) * float64(time.Second)))
		b.pending = 0
		deadline := time.Now().Add(uploadIdleTimeout)
		if b.rateDeadline.Before(deadline) {
			deadline = b.rateDeadline
		}
		if deadlineErr := b.controller.SetReadDeadline(deadline); deadlineErr != nil && err == nil {
			err = deadlineErr
		}
	}
	return n, err
}

func (s *Server) ownsJob(r *http.Request, j *Job) bool {
	if j == nil || !s.tokens.required() {
		return true
	}
	t := requestToken(r)
	if t == nil {
		t = s.tokens.identify(r)
	}
	return t != nil && (t.allows("admin") || j.Owner == "" || j.Owner == t.ID)
}

func (s *Server) job(w http.ResponseWriter, r *http.Request) *Job {
	id := r.PathValue("id")
	j := s.jobs.Get(id)
	if j != nil && !s.ownsJob(r, j) {
		j = nil
	}
	if j == nil {
		if versionedResponse(w) && s.jobs.Expired(id) {
			writeJSON(w, 410, failure{Code: "expired", Error: "The slice has expired."})
		} else {
			fail(w, 404, "couldnt_find_slice_job")
		}
	}
	return j
}
func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	if versionedResponse(w) {
		s.writeSliceStatus(w, r, j, false)
		return
	}
	v, echo := j.View(), r.URL.Query().Get("request") != "0"
	v.Request.Session = ""
	if echo {
		writeJSON(w, 200, v)
		return
	}
	var record map[string]json.RawMessage
	if json.Unmarshal(v.Slice, &record) == nil && record["submission"] != nil {
		delete(record, "submission")
		v.Slice, _ = json.Marshal(record)
	}
	writeJSON(w, 200, struct {
		JobView
		Request *struct{} `json:"request,omitempty"`
	}{JobView: v})
}

func (s *Server) surfaceGrid(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	var record map[string]json.RawMessage
	if !j.Previewable() || json.Unmarshal(j.Record(), &record) != nil || record["surface_grid"] == nil {
		fail(w, 404, "surface_preview_grid_isnt")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	writeJSON(w, 200, record["surface_grid"])
}
func (s *Server) deleteJob(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	if s.jobs.Cancel(j) || !j.State().Finished() {
		writeJSON(w, 202, map[string]string{"id": j.ID, "state": "cancelling"})
		return
	}
	if err := s.jobs.Remove(j); err != nil {
		fail(w, 500, "couldnt_remove_job", err.Error())
		return
	}
	w.WriteHeader(204)
}
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	if j.AwaitFinished(r.Context()) != StateDone {
		fail(w, 409, "job_doesnt_have_finished")
		return
	}
	if refusal := j.curveRefusal(); refusal != "" && previewableRequest(j.Request) {
		writeJSON(w, 409, map[string]string{"error": refusal, "code": "could_not_curve"})
		return
	}
	path, name := j.OutputPath(j.Request.Output), j.DownloadName()
	if j.Request.MeshOp != "" {
		path, name = j.OutputPath(meshExt(j.Request)), outputBase(j.Request)+"."+meshExt(j.Request)
	}
	if j.Request.Cut != "" {
		side := r.URL.Query().Get("piece")
		if !validPiece(side) {
			fail(w, 400, "cut_jobs_download_needs")
			return
		}
		path, name = j.PiecePath(side), outputBase(j.Request)+"."+side+".stl"
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			j.setState(StateStale, "completed output is unavailable; slice again")
			writeJSON(w, 410, map[string]string{"error": "Oops! That sliced file has expired. Please slice the plate again.", "code": "job_output_expired", "recovery": "slice_again"})
		} else {
			fail(w, 503, "couldnt_open_exported_file")
		}
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, 500, "http_internal", err.Error())
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	if strings.HasSuffix(path, ".3mf") || r.Header.Get("Range") != "" {
		http.ServeContent(w, r, st.Name(), st.ModTime(), f)
		return
	}
	serveGzipped(w, r, path, st, ".gz", `W/"%x-%x"`, func(src io.Reader, dst io.Writer, _ func() error) error {
		_, err := io.Copy(dst, src)
		return err
	})
}

var explodedName = regexp.MustCompile(`^object-[0-9]+-volume-[0-9]+\.3mf$`)

func (s *Server) exploded(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	name := r.PathValue("name")
	if !j.Request.Explode || j.State() != StateDone || !explodedName.MatchString(name) {
		fail(w, 404, "couldnt_find_extracted_model")
		return
	}
	f, err := os.Open(filepath.Join(j.ExplodedDir(), name))
	if err != nil {
		fail(w, 404, "couldnt_find_extracted_model")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, 500, "http_internal", err.Error())
		return
	}
	w.Header().Set("Content-Type", "model/3mf")
	serveStream(w, r, f, st, "private, max-age=300, must-revalidate")
}

func (s *Server) moves(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	path := j.MovesPath()
	if r.URL.Query().Get("extended") == "1" {
		if _, err := os.Stat(j.ExtendedMovesPath()); err == nil {
			path = j.ExtendedMovesPath()
		}
	}
	f, err := os.Open(path)
	if err != nil || !j.Previewable() {
		if f != nil {
			f.Close()
		}
		fail(w, 404, "toolpath_preview_data_isnt")
		return
	}
	st, err := f.Stat()
	f.Close()
	if err != nil {
		fail(w, 500, "http_internal", err.Error())
		return
	}
	serveMoves(w, r, path, st)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	from := 0
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		n, err := strconv.Atoi(last)
		if err != nil || n < 0 {
			fail(w, 400, "invalid_last_event_id")
			return
		}
		j.mu.Lock()
		latest := j.nextEvent
		j.mu.Unlock()
		if n > latest {
			fail(w, 400, "last_event_id_ahead")
			return
		}
		from = n
	}
	controller := http.NewResponseController(w)
	if _, ok := w.(http.Flusher); !ok {
		fail(w, 500, "live_progress_streaming_isnt")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	defer controller.SetWriteDeadline(time.Time{})
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		if err := controller.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
			return
		}
		events, changed, done := j.EventsSince(from)
		for _, e := range events {
			b, _ := json.Marshal(e)
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.ID, e.Type, b); err != nil {
				return
			}
			from = e.ID
		}
		if err := controller.Flush(); err != nil {
			return
		}
		if done {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-heartbeat.C:
			if err := controller.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
				return
			}
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		}
	}
}

func spaFiles(dir, resources string, page func(*http.Request, []byte) []byte) http.Handler {
	cache := &staticCache{files: map[string]staticEntry{}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(405)
			return
		}
		if build := cache.build(dir); build != "" {
			w.Header().Set("X-Build", build)
		}
		clean := path.Clean("/" + r.URL.Path)
		if clean == "/metrics" || clean == "/api" || strings.HasPrefix(clean, "/api/") {
			http.NotFound(w, r)
			return
		}
		relative := filepath.FromSlash(strings.TrimPrefix(clean, "/"))
		if strings.Contains(r.URL.Path, "\\") || (relative != "" && !filepath.IsLocal(relative)) {
			http.NotFound(w, r)
			return
		}
		file := filepath.Join(dir, relative)
		st, err := os.Stat(file)
		if err == nil && st.IsDir() {
			file = filepath.Join(file, "index.html")
			st, err = os.Stat(file)
		}
		if err != nil && resources != "" && strings.HasPrefix(clean, "/profiles/") {
			if ext := strings.ToLower(path.Ext(clean)); ext == ".png" || ext == ".stl" || ext == ".svg" {
				file = filepath.Join(resources, relative)
				st, err = os.Stat(file)
			}
		}
		if err != nil {
			if strings.HasPrefix(clean, "/images/") || strings.HasPrefix(clean, "/profiles/") || filepath.Ext(clean) != "" {
				http.NotFound(w, r)
				return
			}
			file = filepath.Join(dir, "index.html")
			st, err = os.Stat(file)
		}
		if err != nil || !st.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		cache.serve(w, r, file, st, page)
	})
}

func cutJoinError(req JobRequest) string {
	if req.CutConnectors == "" && req.CutDovetail == "" {
		return ""
	}
	var connectors []map[string]any
	var dovetail map[string]any
	switch {
	case req.CutConnectors != "" && req.CutDovetail != "":
		return "a dovetail cut takes no separate connectors"
	case req.CutKeep != "both":
		return "connectors and dovetails need cut_keep both"
	case req.CutConnectors != "" && (json.Unmarshal([]byte(req.CutConnectors), &connectors) != nil || len(connectors) == 0 || len(connectors) > 256):
		return "cut_connectors must be a JSON array of 1 to 256 connectors"
	case req.CutDovetail != "" && json.Unmarshal([]byte(req.CutDovetail), &dovetail) != nil:
		return "cut_dovetail must be a JSON object"
	}
	return ""
}

func validCutPlane(plane string) bool {
	fields := strings.Split(plane, ",")
	if len(fields) != 1 && len(fields) != 6 {
		return false
	}
	v := make([]float64, len(fields))
	for i, f := range fields {
		x, err := strconv.ParseFloat(strings.TrimSpace(f), 64)
		if err != nil || math.IsNaN(x) || math.IsInf(x, 0) {
			return false
		}
		v[i] = x
	}
	return len(v) == 1 || math.Hypot(math.Hypot(v[3], v[4]), v[5]) > 1e-9
}

var handyModels = map[string]bool{"OrcaCube_v2.drc": true, "OrcaPlug_v2.drc": true, "OrcaSliced.3mf": true, "OrcaBadge.3mf": true,
	"OrcaToleranceTest.drc": true, "3DBenchy.drc": true, "calicat.drc": true, "ksr_fdmtest_v4.drc": true, "Voron_Design_Cube_v7.drc": true,
	"Stanford_Bunny.drc": true, "Orca_stringhell.drc": true}

func allSTL(files []string) bool {
	for _, f := range files {
		if !strings.EqualFold(filepath.Ext(f), ".stl") {
			return false
		}
	}
	return true
}

var fontID = regexp.MustCompile(`^[A-Za-z0-9_ .-]{1,80}$`)

func (s *Server) embossFonts(w http.ResponseWriter, r *http.Request) {
	s.fontsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, s.cfg.Tool, "--emboss-fonts", "--profiles", filepath.Join(s.cfg.Resources, "profiles"))
		cmd.Env = engineEnv(os.TempDir())
		configureKill(cmd)
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.Output()
		var catalog struct {
			Fonts []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"fonts"`
		}
		if err == nil {
			err = json.Unmarshal(out, &catalog)
		}
		if err != nil {
			s.fontsErr = fmt.Errorf("font catalog: %w", err)
			return
		}
		s.fonts, _ = json.Marshal(map[string]any{"fonts": catalog.Fonts})
	})
	if s.fonts == nil {
		fail(w, 500, "http_internal", fmt.Sprint(s.fontsErr))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(s.fonts)
}

func (s *Server) handyModel(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !handyModels[name] {
		fail(w, 404, "unrecognized_built_sample_model")
		return
	}
	f, err := os.Open(filepath.Join(s.cfg.Resources, "handy_models", name))
	if err != nil {
		fail(w, 404, "built_sample_model_isnt")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, 500, "http_internal", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func (s *Server) jobTransitions(w http.ResponseWriter, r *http.Request) {
	if j := s.job(w, r); j != nil {
		writeJSON(w, 200, j.Transitions())
	}
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	if j := s.job(w, r); j != nil {
		s.jobs.Cancel(j)
		if versionedResponse(w) {
			s.writeSliceStatus(w, r, j, false)
			return
		}
		v := j.View()
		v.Request.Session = ""
		writeJSON(w, 200, v)
	}
}

func (s *Server) retryJob(w http.ResponseWriter, r *http.Request) {
	key, err := submissionKey(idempotencyScope(r), r.Header.Get("Idempotency-Key"))
	if err != nil {
		fail(w, 400, "http_invalid", err.Error())
		return
	}
	existing, finish, err := s.jobs.reserve(r.Context(), key)
	if err != nil {
		fail(w, 408, "http_timeout", err.Error())
		return
	}
	if existing != nil {
		if versionedResponse(w) {
			s.writeSliceAccepted(w, r, existing)
			return
		}
		w.Header().Set("Location", "/api/jobs/"+existing.ID)
		v := existing.View()
		v.Request.Session = ""
		writeJSON(w, 202, v)
		return
	}
	var accepted *Job
	defer func() {
		if finish != nil {
			finish(accepted)
		}
	}()
	parent := s.job(w, r)
	if parent == nil {
		return
	}
	j, err := s.jobs.Retry(parent, s.clientIP(r))
	if err != nil {
		admissionFailure(w, err)
		return
	}
	j.IdempotencyKey = key
	if t := requestToken(r); t != nil {
		j.Owner = t.ID
	}
	req := j.Request
	presets, problem := s.resolveJobProfiles(&req)
	if problem != nil {
		s.jobs.releaseUpload(j)
		os.RemoveAll(j.Dir)
		problem.write(w)
		return
	}
	if problem := s.validateJobMethods(j, req, presets); problem != nil {
		s.jobs.releaseUpload(j)
		os.RemoveAll(j.Dir)
		writeJSON(w, 409, problem)
		return
	}
	if err := s.captureSubmission(j, &req, presets); err != nil {
		s.jobs.releaseUpload(j)
		os.RemoveAll(j.Dir)
		fail(w, 500, "couldnt_save_retry_settings")
		return
	}
	j.Request = req
	if err := s.jobs.Start(j); err != nil {
		s.jobs.releaseUpload(j)
		os.RemoveAll(j.Dir)
		admissionFailure(w, err)
		return
	}
	accepted = j
	if versionedResponse(w) {
		finish(j)
		finish = nil
		s.writeSliceAccepted(w, r, j)
		return
	}
	w.Header().Set("Location", "/api/jobs/"+j.ID)
	v := j.View()
	v.Request.Session = ""
	writeJSON(w, 202, v)
}

type HealthState string

const (
	HealthUnknown     HealthState = "unknown"
	HealthHealthy     HealthState = "healthy"
	HealthDegraded    HealthState = "degraded"
	HealthQualified   HealthState = "qualified"
	HealthUnqualified HealthState = "unqualified"
)

var engineTransitions = map[HealthState]map[HealthState]bool{
	HealthUnknown:  {HealthHealthy: true, HealthDegraded: true},
	HealthHealthy:  {HealthDegraded: true},
	HealthDegraded: {},
}
var artifactTransitions = map[HealthState]map[HealthState]bool{
	HealthUnknown:     {HealthUnqualified: true, HealthQualified: true},
	HealthUnqualified: {HealthQualified: true},
	HealthQualified:   {HealthUnqualified: true},
}

type engineHealth struct {
	mu            sync.Mutex
	state         HealthState
	artifactState HealthState
	reason        string
	manifest      map[string]any
	tool          os.FileInfo
	outputs       map[string]bool
}

func moveHealth(table map[HealthState]map[HealthState]bool, field *HealthState, next HealthState, what string) bool {
	if *field == next {
		return true
	}
	if !table[*field][next] {
		log.Printf("illegal %s transition %s -> %s", what, *field, next)
		return false
	}
	log.Printf("%s %s -> %s", what, *field, next)
	*field = next
	return true
}

func (h *engineHealth) setEngine(next HealthState) {
	if moveHealth(engineTransitions, &h.state, next, "engine health") && next == HealthDegraded {
		h.setArtifact(HealthUnqualified)
		h.outputs = nil
	}
}

func (h *engineHealth) setArtifact(next HealthState) {
	moveHealth(artifactTransitions, &h.artifactState, next, "artifact qualification")
}

func (h *engineHealth) wireState() HealthState {
	if h.state != HealthDegraded && h.artifactState != HealthUnknown {
		return h.artifactState
	}
	return h.state
}

func (h *engineHealth) qualifiedOutput(hash string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.outputs[hash]
}

func bundleFileHash(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func bundleResourceHash(root string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("nonregular resource")
		}
		digest, err := bundleFileHash(name)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%s\n", filepath.ToSlash(relative), digest)
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func newEngineHealth(c Config) *engineHealth {
	h := &engineHealth{state: HealthUnknown, artifactState: HealthUnknown}
	st, err := os.Stat(c.Tool)
	if err != nil || !st.Mode().IsRegular() {
		h.reason = "engine executable unavailable"
		h.setEngine(HealthDegraded)
		return h
	}
	h.tool = st
	h.setEngine(HealthHealthy)
	raw, binary, resources := c.Engine.Manifest, c.Engine.Binary, c.Engine.Resources
	if raw == nil {
		return h
	}
	h.setArtifact(HealthUnqualified)
	var manifest struct {
		PublicationMain string            `json:"publication_main_sha"`
		Platform        *artifactPlatform `json:"platform"`
		Backend         string            `json:"backend"`
		Source          string            `json:"source_sha"`
		Available       bool              `json:"available"`
		Preview         bool              `json:"preview_ready"`
		Curved          bool              `json:"validated_curved_benchy_clearance"`
		Wave            bool              `json:"validated_wave_export"`
		Features        map[string]bool   `json:"features"`
	}
	if json.Unmarshal(raw, &manifest) != nil || !manifest.Available {
		h.reason = "artifact manifest says the engine is unavailable"
		h.setEngine(HealthDegraded)
		return h
	}
	qualified := c.Engine.Qualified
	if qualified {
		h.outputs = c.Engine.Outputs
		h.setArtifact(HealthQualified)
	} else {
		h.reason = c.Engine.Unqualified
		log.Printf("engine not qualified: %s", h.reason)
	}
	wave := qualified && manifest.Preview && manifest.Wave && manifest.Features["nonplanar_wave"]
	modes := []string{}
	if wave {
		modes = append(modes, "whole")
	}
	h.manifest = map[string]any{"backend": manifest.Backend, "source_sha": manifest.Source, "publication_main_sha": manifest.PublicationMain, "platform": manifest.Platform,
		"validated": manifest.Preview, "preview_ready": manifest.Preview, "print_qualified": qualified,
		"binary_sha256": binary, "resources_sha256": resources, "wave_modes": modes,
		"features":            map[string]bool{"curved_tops": manifest.Preview && manifest.Curved, "nonplanar_wave": wave},
		"qualification_scope": "exact audited reference outputs"}
	return h
}

type artifactPlatform struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

func runningPlatform() artifactPlatform {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	return artifactPlatform{OS: runtime.GOOS, Arch: arch}
}

func (h *engineHealth) snapshot(tool string) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, err := os.Stat(tool)
	if h.state != HealthDegraded && (err != nil || h.tool == nil || !os.SameFile(st, h.tool) || st.Size() != h.tool.Size() || !st.ModTime().Equal(h.tool.ModTime())) {
		h.reason = "engine executable changed since the service started; restart the service"
		h.manifest = nil
		h.setEngine(HealthDegraded)
	}
	return map[string]any{"engine_state": h.wireState(), "artifact_state": h.artifactState, "reason": h.reason,
		"artifact_manifest": h.manifest}
}

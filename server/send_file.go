package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"unicode"
)

type sendFileWriter struct {
	http.ResponseWriter
	status int
}

func (w *sendFileWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *sendFileWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.ResponseWriter.Write(b)
}

func (w *sendFileWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) sendFile(w http.ResponseWriter, r *http.Request) {
	if s.sends.store == nil {
		fail(w, 403, "printer_network_connections_disabled")
		return
	}
	p := s.sends.printer(r.PathValue("printer"))
	if p == nil || p.Kind == "bambu-connect" {
		fail(w, 404, "printer_isnt_connected_add")
		return
	}
	name := r.URL.Query().Get("name")
	lower := strings.ToLower(name)
	output := ""
	switch {
	case strings.HasSuffix(lower, ".gcode.3mf"):
		output = "gcode.3mf"
	case strings.HasSuffix(lower, ".gcode"):
		output = "gcode"
	}
	if output == "" || strings.ContainsAny(name, "/\\") || len(name) > 240 || strings.HasPrefix(name, ".") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		fail(w, 400, "send_file_name_invalid")
		return
	}
	start := r.URL.Query().Get("start") == "1" || r.URL.Query().Get("start") == "true"
	j, err := s.jobs.NewJob(s.clientIP(r))
	if err != nil {
		admissionFailure(w, err)
		return
	}
	drop := func() {
		s.jobs.releaseUpload(j)
		s.jobs.Remove(j)
	}
	if t := requestToken(r); t != nil {
		j.Owner = t.ID
	}
	j.Request = JobRequest{Output: output, Filename: name}
	out, err := os.OpenFile(j.OutputPath(output), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		drop()
		fail(w, 500, "couldnt_read_exported_print")
		return
	}
	n, err := io.Copy(out, http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadSize))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil || n == 0 {
		drop()
		fail(w, 400, "send_file_empty")
		return
	}
	j.mu.Lock()
	j.setStateLocked(StateQueued, "")
	j.setStateLocked(StatePreparing, "")
	j.setStateLocked(StateDone, "")
	j.resultReady = true
	j.mu.Unlock()
	s.jobs.mu.Lock()
	delete(s.jobs.uploads, j.ID)
	s.jobs.jobs[j.ID] = j
	s.jobs.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"printer": p.Printer, "start": start, "filename": name})
	forward, err := http.NewRequestWithContext(r.Context(), "POST", "/api/jobs/"+j.ID+"/send", bytes.NewReader(body))
	if err != nil {
		drop()
		fail(w, 500, "http_internal")
		return
	}
	forward.RemoteAddr, forward.Host, forward.TLS = r.RemoteAddr, r.Host, r.TLS
	forward.Header = r.Header.Clone()
	forward.Header.Set("Content-Type", "application/json")
	forward.SetPathValue("id", j.ID)
	rec := &sendFileWriter{ResponseWriter: w}
	s.sendJob(rec, forward)
	if rec.status != 202 {
		drop()
	}
}

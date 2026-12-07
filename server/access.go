package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
	default:
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
	}
	return true
}

func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func setAccessCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int, path string) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: value, Path: path, MaxAge: maxAge, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")})
}

func (s *Server) saveAccess(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
		fail(w, 400, "access_token_body")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.tokens.mu.Lock()
	err := s.tokens.loadLocked()
	var token *Token
	if err == nil {
		token = s.tokens.bySecretLocked(strings.TrimSpace(in.Token))
	}
	s.tokens.mu.Unlock()
	if err != nil {
		fail(w, 503, "http_internal", "Token storage isn't available right now.")
		return
	}
	if token == nil {
		fail(w, 401, "access_token_wrong")
		return
	}
	secret, err := s.tokens.startSession(token)
	if err != nil {
		fail(w, 503, "http_internal", "Oops! Couldn't save that session.")
		return
	}
	setAccessCookie(w, r, secret, int(sessionTTL.Seconds()), requestCookiePath(r))
	w.WriteHeader(204)
}

func (s *Server) forgetAccess(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if err := s.tokens.endSession(cookie.Value); err != nil {
			fail(w, 503, "http_internal", "Oops! Couldn't clear that session.")
			return
		}
	}
	current := requestCookiePath(r)
	setAccessCookie(w, r, "", -1, current)
	if base := strings.TrimSuffix("/"+strings.Trim(s.cfg.BasePath, "/"), "/") + "/"; base != current {
		setAccessCookie(w, r, "", -1, base)
	} else if current != "/" {
		setAccessCookie(w, r, "", -1, "/")
	}
	w.WriteHeader(204)
}

func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func forwarded(r *http.Request) bool {
	for _, name := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		if len(r.Header.Values(name)) > 0 {
			return true
		}
	}
	return false
}

func scopePath(r *http.Request) (string, bool) {
	parts := strings.Split(r.URL.EscapedPath(), "/")
	for i, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil {
			return "", false
		}
		parts[i] = strings.ReplaceAll(decoded, "/", "%2F")
	}
	return strings.Join(parts, "/"), true
}

func routeScope(r *http.Request) string {
	path, ok := scopePath(r)
	if !ok {
		return "admin"
	}
	switch path {
	case "/api/healthz", "/api/access":
		return ""
	}
	if !strings.HasPrefix(path, "/api/") && path != "/metrics" {
		return ""
	}
	if path == "/api/tokens" || strings.HasPrefix(path, "/api/tokens/") {
		return "admin"
	}
	if path == "/api/tickets" || r.Method == "GET" || r.Method == "HEAD" {
		return "read"
	}
	switch path {
	case "/api/resolve", "/api/slot-offer", "/api/library/import", "/api/library/import/resolve", "/api/library/export":
		return "read"
	case "/api/jobs", "/api/blobs", "/api/patch-preview", "/api/top-surfaces", "/api/top-surfaces/plan", "/api/imports/url":
		return "slice"
	}
	if strings.HasPrefix(path, "/api/blobs/") {
		return "slice"
	}
	if path == "/api/handoffs" {
		return "slice"
	}
	if rest, ok := strings.CutPrefix(path, "/api/handoffs/"); ok {
		if id, action, _ := strings.Cut(rest, "/"); id != "" && (action == "" || action == "opened") {
			return "slice"
		}
	}
	switch path {
	case "/api/preferences", "/api/session", "/api/folders":
		return "slice"
	}
	for _, prefix := range []string{"/api/projects/", "/api/drafts/", "/api/project-leases/", "/api/assets/", "/api/folders/"} {
		if strings.HasPrefix(path, prefix) {
			return "slice"
		}
	}
	if strings.HasPrefix(path, "/api/jobs/") {
		if strings.Contains(strings.TrimPrefix(path, "/api/jobs/"), "/send") {
			return "print"
		}
		return "slice"
	}
	if strings.HasPrefix(path, "/api/versions/") && (strings.HasSuffix(path, "/seal") || strings.HasSuffix(path, "/slice") || strings.HasSuffix(path, "/open-slice")) {
		return "slice"
	}
	if strings.HasPrefix(path, "/api/printer-slots/") {
		return "print"
	}
	if r.Method == "POST" && strings.HasPrefix(path, "/api/printer-connections/") {
		id, action, ok := strings.Cut(strings.TrimPrefix(path, "/api/printer-connections/"), "/")
		if ok && id != "" {
			switch action {
			case "control", "device", "tray", "ams":
				return "print"
			}
		}
	}
	return "admin"
}

func (s *Server) tokenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tokens", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		list, err := s.tokens.list()
		if err != nil {
			fail(w, 503, "http_internal", "Token storage isn't available right now.")
			return
		}
		writeJSON(w, 200, map[string]any{"tokens": list})
	})
	mux.HandleFunc("POST /api/tokens", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var in tokenRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
			fail(w, 400, "http_invalid", "Give your token a name and at least one scope.")
			return
		}
		actor := s.tokens.identify(r)
		if actor == nil && !s.tokens.required() && (!loopbackPeer(r) || !loopbackHost(r.Host) || forwarded(r) || !loopbackHost(s.clientIP(r))) {
			fail(w, 403, "first_token_local")
			return
		}
		token, secret, err := s.tokens.create(actor, in.Name, in.Scopes)
		switch {
		case errors.Is(err, errTokenRequired):
			fail(w, 401, "access_token_required")
			return
		case errors.Is(err, errTokenStorage):
			fail(w, 503, "http_internal", "Token storage isn't available right now.")
			return
		case err != nil:
			fail(w, 400, "http_invalid", err.Error())
			return
		}
		token.Hash = ""
		writeJSON(w, 201, createdToken{Token: token, Secret: secret})
	})
	mux.HandleFunc("DELETE /api/tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ok, err := s.tokens.revoke(r.PathValue("id"))
		switch {
		case errors.Is(err, errLastAdmin):
			fail(w, 409, "http_invalid", "Revoke the other tokens before removing the last admin token.")
		case err != nil:
			fail(w, 503, "http_internal", "Token storage isn't available right now.")
		case !ok:
			fail(w, 404, "http_invalid", "Couldn't find a token with that ID.")
		default:
			w.WriteHeader(204)
		}
	})
	mux.HandleFunc("POST /api/tickets", func(w http.ResponseWriter, r *http.Request) {
		token := s.tokens.identify(r)
		if token == nil {
			fail(w, 401, "access_token_required")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 201, map[string]any{"ticket": s.tokens.ticket(token), "expires_in": 60})
	})
}

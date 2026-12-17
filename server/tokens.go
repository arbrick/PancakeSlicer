package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

var errTokenRequired = errors.New("admin token required")
var errFirstTokenAdmin = errors.New("your first token needs the admin scope")
var errLastAdmin = errors.New("revoke the other tokens before removing the last admin token")
var errTokenStorage = errors.New("token storage isn't available right now")

var tokenScopes = []string{"read", "slice", "print", "admin"}

type Token struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Scopes     []string  `json:"scopes" doc:"read, slice, print, admin; slice and print include read, admin includes all"`
	Created    time.Time `json:"created"`
	LastUsed   time.Time `json:"last_used,omitzero"`
	Ephemeral  bool      `json:"ephemeral,omitempty" doc:"Only lasts for this run of the service (the desktop app's own token)"`
	Configured bool      `json:"configured,omitempty" doc:"Set by ORCA_WEB_BEARER_TOKEN; replaced when that variable changes"`
	Hash       string    `json:"hash,omitempty"`
	revocable  bool
}

type tokenRequest struct {
	Name      string   `json:"name"`
	Scopes    []string `json:"scopes"`
	Ephemeral bool     `json:"ephemeral,omitempty"`
}

type createdToken struct {
	Token
	Secret string `json:"token" doc:"The secret token—copy it now, it's only shown once"`
}

type tokenSession struct {
	Hash    string    `json:"hash"`
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
}

type tokenDoc struct {
	Schema   int            `json:"schema"`
	Tokens   []Token        `json:"tokens"`
	Sessions []tokenSession `json:"sessions"`
}

type tokenStore struct {
	mu                sync.Mutex
	path              string
	doc               tokenDoc
	modified          time.Time
	ephemeral         []Token
	ephemeralSessions []tokenSession
	tickets           map[string]ticket
	used              map[string]time.Time
}

type ticket struct {
	token   string
	expires time.Time
}

const sessionCookie = "pancake_session"
const sessionTTL = 30 * 24 * time.Hour
const maxSessions = 256
const maxTickets = 1024

var tokenName = regexp.MustCompile(`^[^\x00-\x1f]{1,80}$`)

func newTokenStore(dataDir string) (*tokenStore, error) {
	st := &tokenStore{path: filepath.Join(dataDir, "tokens.json"), tickets: map[string]ticket{}, used: map[string]time.Time{}}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st, st.loadLocked()
}

func (st *tokenStore) loadLocked() error {
	info, err := os.Stat(st.path)
	if errors.Is(err, os.ErrNotExist) {
		st.doc = tokenDoc{Schema: 1}
		st.modified = time.Time{}
		return nil
	}
	if err != nil {
		return err
	}
	if info.ModTime().Equal(st.modified) {
		return nil
	}
	b, err := os.ReadFile(st.path)
	if err != nil {
		return err
	}
	var doc tokenDoc
	if err := json.Unmarshal(b, &doc); err != nil || doc.Schema != 1 {
		return fmt.Errorf("%s: couldn't read the token file", st.path)
	}
	st.doc, st.modified = doc, info.ModTime()
	return nil
}

func (st *tokenStore) saveLocked() error {
	b, err := json.MarshalIndent(st.doc, "", " ")
	if err != nil {
		return err
	}
	st.modified = time.Time{}
	if err := durableWrite(st.path, b); err != nil {
		return err
	}

	return nil
}

func randomText(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func validScopes(scopes []string) error {
	if len(scopes) == 0 {
		return errors.New("pick at least one scope: read, slice, print, or admin")
	}
	for _, s := range scopes {
		if !slices.Contains(tokenScopes, s) {
			return fmt.Errorf("unknown scope %q—use read, slice, print, or admin", s)
		}
	}
	return nil
}

func (st *tokenStore) newTokenIDLocked() string {
	for {
		b := make([]byte, 8)
		rand.Read(b)
		id := hex.EncodeToString(b)
		if st.byIDLocked(id) == nil {
			return id
		}
	}
}

func mintToken(id, name string, scopes []string, secret string) (Token, string) {
	if secret == "" {
		secret = "pk_" + id + "_" + randomText(32)
	}
	scopes = slices.Clone(scopes)
	sort.Strings(scopes)
	return Token{ID: id, Name: name, Scopes: slices.Compact(scopes), Created: time.Now().UTC(), Hash: hashSecret(secret)}, secret
}

func (st *tokenStore) create(actor *Token, name string, scopes []string, ephemeral bool) (Token, string, error) {
	if !tokenName.MatchString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return Token{}, "", errors.New("give the token a name between 1 and 80 characters")
	}
	if err := validScopes(scopes); err != nil {
		return Token{}, "", err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.loadLocked(); err != nil {
		return Token{}, "", errTokenStorage
	}
	if len(st.doc.Tokens)+len(st.ephemeral) > 0 && (actor == nil || st.byIDLocked(actor.ID) == nil || !actor.allows("admin")) {
		return Token{}, "", errTokenRequired
	}
	if len(st.doc.Tokens) == 0 && len(st.ephemeral) == 0 {
		if ephemeral {
			return Token{}, "", errTokenRequired
		}
		if !slices.Contains(scopes, "admin") {
			return Token{}, "", errFirstTokenAdmin
		}
	}
	if ephemeral {
		t, secret := mintToken(st.newTokenIDLocked(), name, scopes, "")
		t.Ephemeral = true
		t.revocable = true
		st.ephemeral = append(st.ephemeral, t)
		return t, secret, nil
	}
	for _, t := range st.doc.Tokens {
		if t.Name == name {
			return Token{}, "", fmt.Errorf("there's already a token named %q", name)
		}
	}
	t, secret := mintToken(st.newTokenIDLocked(), name, scopes, "")
	st.doc.Tokens = append(st.doc.Tokens, t)
	if err := st.saveLocked(); err != nil {
		st.doc.Tokens = st.doc.Tokens[:len(st.doc.Tokens)-1]
		return Token{}, "", errTokenStorage
	}
	return t, secret, nil
}

func (st *tokenStore) addEphemeral(name, secret string, scopes []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	t, _ := mintToken(st.newTokenIDLocked(), name, scopes, secret)
	t.Ephemeral = true
	st.ephemeral = append(st.ephemeral, t)
}

func (st *tokenStore) addConfigured(secret string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	hash := hashSecret(secret)
	t, _ := mintToken("c"+hash[:15], "configured token", []string{"admin"}, secret)
	t.Configured = true
	st.ephemeral = append(st.ephemeral, t)
}

func (st *tokenStore) revoke(id string) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.loadLocked(); err != nil {
		return false, err
	}
	if e := slices.IndexFunc(st.ephemeral, func(t Token) bool { return t.ID == id && t.revocable }); e >= 0 {
		st.ephemeral = slices.Delete(st.ephemeral, e, e+1)
		st.ephemeralSessions = slices.DeleteFunc(st.ephemeralSessions, func(s tokenSession) bool { return s.Token == id })
		return true, nil
	}
	i := slices.IndexFunc(st.doc.Tokens, func(t Token) bool { return t.ID == id })
	if i < 0 {
		return false, nil
	}
	if st.doc.Tokens[i].allows("admin") && len(st.doc.Tokens) > 1 &&
		!slices.ContainsFunc(st.doc.Tokens, func(t Token) bool { return t.ID != id && t.allows("admin") }) {
		return false, errLastAdmin
	}
	st.doc.Tokens = slices.Delete(st.doc.Tokens, i, i+1)
	st.doc.Sessions = slices.DeleteFunc(st.doc.Sessions, func(s tokenSession) bool { return s.Token == id })
	return true, st.saveLocked()
}

func (st *tokenStore) list() ([]Token, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.loadLocked(); err != nil {
		return nil, err
	}
	out := append(append([]Token{}, st.ephemeral...), st.doc.Tokens...)
	for i := range out {
		if at, ok := st.used[out[i].ID]; ok {
			out[i].LastUsed = at
		}
		out[i].Hash = ""
	}
	return out, nil
}

func (st *tokenStore) required() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.loadLocked() != nil {
		return true
	}
	return len(st.doc.Tokens)+len(st.ephemeral) > 0
}

func (st *tokenStore) bySecretLocked(secret string) *Token {
	hash := hashSecret(secret)
	for _, list := range [][]Token{st.ephemeral, st.doc.Tokens} {
		for i := range list {
			if subtle.ConstantTimeCompare([]byte(list[i].Hash), []byte(hash)) == 1 {
				t := list[i]
				t.Scopes = slices.Clone(t.Scopes)
				return &t
			}
		}
	}
	return nil
}

func (st *tokenStore) bySecret(secret string) *Token {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.loadLocked() != nil {
		return nil
	}
	t := st.bySecretLocked(secret)
	if t != nil {
		st.used[t.ID] = time.Now().UTC()
	}
	return t
}

func (st *tokenStore) byIDLocked(id string) *Token {
	for _, list := range [][]Token{st.ephemeral, st.doc.Tokens} {
		for i := range list {
			if list[i].ID == id {
				return &list[i]
			}
		}
	}
	return nil
}

func (st *tokenStore) identify(r *http.Request) *Token {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.loadLocked() != nil {
		return nil
	}
	var t *Token
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		t = st.bySecretLocked(strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")))
	} else if c, err := r.Cookie(sessionCookie); err == nil {
		hash := []byte(hashSecret(c.Value))
		now := time.Now()
		for i := range st.ephemeralSessions {
			if s := &st.ephemeralSessions[i]; subtle.ConstantTimeCompare([]byte(s.Hash), hash) == 1 && now.Before(s.Expires) {
				s.Expires = now.Add(sessionTTL).UTC()
				t = st.byIDLocked(s.Token)
			}
		}
		for _, s := range st.doc.Sessions {
			if t == nil && subtle.ConstantTimeCompare([]byte(s.Hash), hash) == 1 && now.Before(s.Expires) {
				t = st.byIDLocked(s.Token)
			}
		}
	}
	if k := r.URL.Query().Get("ticket"); t == nil && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") && k != "" && (r.Method == "GET" || r.Method == "HEAD") {
		if tk, ok := st.tickets[hashSecret(k)]; ok {
			delete(st.tickets, hashSecret(k))
			if time.Now().Before(tk.expires) {
				if found := st.byIDLocked(tk.token); found != nil {
					read := *found
					read.Scopes = []string{"read"}
					t = &read
				}
			}
		}
	}
	if t != nil {
		st.used[t.ID] = time.Now().UTC()
		copy := *t
		copy.Scopes = slices.Clone(t.Scopes)
		return &copy
	}
	return nil
}

type tokenKey struct{}

func withToken(r *http.Request, t *Token) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), tokenKey{}, t))
}

func requestToken(r *http.Request) *Token {
	t, _ := r.Context().Value(tokenKey{}).(*Token)
	return t
}

func (t *Token) allows(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope || s == "admin" || scope == "read" && (s == "slice" || s == "print") {
			return true
		}
	}
	return false
}

func (st *tokenStore) startSession(t *Token) (string, error) {
	secret := randomText(32)
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.loadLocked(); err != nil {
		return "", err
	}
	now := time.Now()
	session := tokenSession{Hash: hashSecret(secret), Token: t.ID, Expires: now.Add(sessionTTL).UTC()}
	if st.byIDLocked(t.ID) == nil {
		return "", errors.New("token revoked")
	}
	if t.Ephemeral {
		st.ephemeralSessions = capSessions(slices.DeleteFunc(st.ephemeralSessions, func(s tokenSession) bool { return now.After(s.Expires) }))
		st.ephemeralSessions = append(st.ephemeralSessions, session)
		return secret, nil
	}
	st.doc.Sessions = capSessions(slices.DeleteFunc(st.doc.Sessions, func(s tokenSession) bool {
		return now.After(s.Expires) || st.byIDLocked(s.Token) == nil
	}))
	st.doc.Sessions = append(st.doc.Sessions, session)
	return secret, st.saveLocked()
}

func capSessions(list []tokenSession) []tokenSession {
	if len(list) < maxSessions {
		return list
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Expires.Before(list[j].Expires) })
	return slices.Delete(list, 0, len(list)-maxSessions+1)
}

func (st *tokenStore) endSession(secret string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.loadLocked(); err != nil {
		return err
	}
	hash := hashSecret(secret)
	st.ephemeralSessions = slices.DeleteFunc(st.ephemeralSessions, func(s tokenSession) bool { return s.Hash == hash })
	before := len(st.doc.Sessions)
	st.doc.Sessions = slices.DeleteFunc(st.doc.Sessions, func(s tokenSession) bool { return s.Hash == hash })
	if before == len(st.doc.Sessions) {
		return nil
	}
	return st.saveLocked()
}

func (st *tokenStore) ticket(t *Token) string {
	secret := randomText(24)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	for k, v := range st.tickets {
		if now.After(v.expires) {
			delete(st.tickets, k)
		}
	}
	for k := range st.tickets {
		if len(st.tickets) < maxTickets {
			break
		}
		delete(st.tickets, k)
	}
	st.tickets[hashSecret(secret)] = ticket{token: t.ID, expires: now.Add(time.Minute)}
	return secret
}

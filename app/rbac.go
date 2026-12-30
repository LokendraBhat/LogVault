package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
)

// ── RBAC ─────────────────────────────────────────────────────────────────────

type Access struct {
	All       bool
	SourceAll map[string]bool
	Prefixes  map[string][]string
	Wildcards map[string][]string // "folder/name-*" grants, stored without the "*"
}

// wildcardRoot returns the file or folder matched by a wildcard grant that rel
// is or lies in. The "*" never matches across a "/".
func wildcardRoot(w, rel string) (string, bool) {
	if !strings.HasPrefix(rel, w) || rel == "" {
		return "", false
	}
	if i := strings.IndexByte(rel[len(w):], '/'); i >= 0 {
		return rel[:len(w)+i], true
	}
	return rel, true
}

var (
	allowAllAccess = &Access{All: true}
	denyAllAccess  = &Access{}
)

type principal struct {
	name   string
	access *Access
	client string // tells people apart who share a name (no login, one login, one token)
}

type principalKey struct{}

func withPrincipal(ctx context.Context, p *principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func principalFromContext(ctx context.Context) *principal {
	p, _ := ctx.Value(principalKey{}).(*principal)
	return p
}

// userKey identifies who sent a request, for sharing search time fairly.
func userKey(ctx context.Context) string {
	if p := principalFromContext(ctx); p != nil {
		return p.name + "\x00" + p.client
	}
	return ""
}

func accessFromContext(ctx context.Context) *Access {
	if p := principalFromContext(ctx); p != nil && p.access != nil {
		return p.access
	}
	if authModeCurrent == authModeRBAC {
		return denyAllAccess
	}
	return allowAllAccess
}

func accessFromRequest(r *http.Request) *Access {
	return accessFromContext(r.Context())
}

func cleanRelPath(rel string) (string, error) {
	rel = strings.ReplaceAll(rel, "\\", "/")
	var stack []string
	for _, p := range strings.Split(rel, "/") {
		switch p {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return "", errOutside
			}
			stack = stack[:len(stack)-1]
		default:
			if strings.ContainsRune(p, 0) {
				return "", errOutside
			}
			stack = append(stack, p)
		}
	}
	return strings.Join(stack, "/"), nil
}

func (a *Access) Allows(source, rel string) bool {
	if a == nil {
		return false
	}
	rel, err := cleanRelPath(rel)
	if err != nil {
		return false
	}
	if a.All {
		return true
	}
	if a.SourceAll[source] {
		return true
	}
	for _, p := range a.Prefixes[source] {
		if rel == p || strings.HasPrefix(rel, p+"/") {
			return true
		}
	}
	for _, w := range a.Wildcards[source] {
		if _, ok := wildcardRoot(w, rel); ok {
			return true
		}
	}
	return false
}

func (a *Access) AllowsOrAncestor(source, rel string) bool {
	if a == nil {
		return false
	}
	rel, err := cleanRelPath(rel)
	if err != nil {
		return false
	}
	if a.All || a.SourceAll[source] {
		return true
	}
	for _, p := range a.Prefixes[source] {
		if rel == "" || rel == p || strings.HasPrefix(rel, p+"/") || strings.HasPrefix(p, rel+"/") {
			return true
		}
	}
	for _, w := range a.Wildcards[source] {
		if _, ok := wildcardRoot(w, rel); ok || rel == "" || strings.HasPrefix(w, rel+"/") {
			return true
		}
	}
	return false
}

func (a *Access) HasSource(source string) bool {
	if a == nil {
		return false
	}
	if a.All || a.SourceAll[source] {
		return true
	}
	return len(a.Prefixes[source]) > 0 || len(a.Wildcards[source]) > 0
}

// ScopeFor returns the longest granted prefix covering rel. An empty scope
// means the whole source is allowed. For a wildcard grant it is the matched
// folder itself, so agents only ever see plain folder names.
func (a *Access) ScopeFor(source, rel string) (string, bool) {
	if a == nil {
		return "", false
	}
	rel, err := cleanRelPath(rel)
	if err != nil {
		return "", false
	}
	if a.All || a.SourceAll[source] {
		return "", true
	}
	best, ok := "", false
	for _, p := range a.Prefixes[source] {
		if (rel == p || strings.HasPrefix(rel, p+"/")) && (!ok || len(p) > len(best)) {
			best, ok = p, true
		}
	}
	for _, w := range a.Wildcards[source] {
		if root, match := wildcardRoot(w, rel); match && (!ok || len(root) > len(best)) {
			best, ok = root, true
		}
	}
	return best, ok
}

// PrefixesUnder returns a copy of relevant grant prefixes that are equal to
// or below rel (used when rel is an ancestor folder being browsed/searched).
// Prefixes inside another returned prefix are left out.
func (a *Access) PrefixesUnder(source, rel string) []string {
	if a == nil {
		return nil
	}
	if a.All || a.SourceAll[source] {
		return []string{""}
	}
	rel, err := cleanRelPath(rel)
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range a.Prefixes[source] {
		if rel == "" || p == rel || strings.HasPrefix(p, rel+"/") {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(x, y string) int { return len(x) - len(y) })
	roots := out[:0]
	for _, p := range out {
		if !slices.ContainsFunc(roots, func(r string) bool { return p == r || strings.HasPrefix(p, r+"/") }) {
			roots = append(roots, p)
		}
	}
	return roots
}

func mergeAccess(dst *Access, src *Access) {
	if src == nil {
		return
	}
	if src.All {
		dst.All = true
	}
	for s := range src.SourceAll {
		if dst.SourceAll == nil {
			dst.SourceAll = map[string]bool{}
		}
		dst.SourceAll[s] = true
	}
	for s, ps := range src.Prefixes {
		if dst.Prefixes == nil {
			dst.Prefixes = map[string][]string{}
		}
		dst.Prefixes[s] = append(dst.Prefixes[s], ps...)
	}
	for s, ws := range src.Wildcards {
		if dst.Wildcards == nil {
			dst.Wildcards = map[string][]string{}
		}
		dst.Wildcards[s] = append(dst.Wildcards[s], ws...)
	}
}

// ── Password hashes ──────────────────────────────────────────────────────────

const defaultPBKDF2Iterations = 600000

type passwordHash struct {
	iter int
	salt []byte
	hash []byte
}

func parsePasswordHash(s string) (passwordHash, error) {
	parts := strings.Split(s, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return passwordHash{}, errors.New("invalid password_hash format")
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 10000 || iter > 2000000 {
		return passwordHash{}, errors.New("invalid password_hash iterations")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 16 {
		return passwordHash{}, errors.New("invalid password_hash salt")
	}
	hash, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(hash) != 32 {
		return passwordHash{}, errors.New("invalid password_hash digest")
	}
	return passwordHash{iter: iter, salt: salt, hash: hash}, nil
}

func (p passwordHash) verify(pass string) bool {
	derived, err := pbkdf2.Key(sha256.New, pass, p.salt, p.iter, len(p.hash))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derived, p.hash) == 1
}

func makePasswordHash(pass string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hash, err := pbkdf2.Key(sha256.New, pass, salt, defaultPBKDF2Iterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", defaultPBKDF2Iterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash)), nil
}

// ── RBAC config ──────────────────────────────────────────────────────────────

type rbacGroupConfig struct {
	Allow []string `json:"allow"`
}

type rbacTokenConfig struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

type rbacUserConfig struct {
	PasswordHash string            `json:"password_hash"`
	Groups       []string          `json:"groups"`
	Allow        []string          `json:"allow"`
	Tokens       []rbacTokenConfig `json:"tokens"`
}

type rbacConfig struct {
	Groups map[string]rbacGroupConfig `json:"groups"`
	Users  map[string]rbacUserConfig  `json:"users"`
}

type rbacUser struct {
	name         string
	passwordHash passwordHash
	access       *Access
}

type rbacStore struct {
	users      map[string]*rbacUser
	tokenUsers map[string]string // sha256 hex -> username
	dummyHash  passwordHash
}

var rbac *rbacStore

func knownSource(id string) bool {
	if id == localSource {
		return true
	}
	_, ok := remoteSources[id]
	return ok
}

func parseGrants(raw []string) (*Access, error) {
	acc := &Access{SourceAll: map[string]bool{}, Prefixes: map[string][]string{}, Wildcards: map[string][]string{}}
	for _, g := range raw {
		if g == "*" {
			acc.All = true
			continue
		}
		source, rest, ok := strings.Cut(g, ":")
		if !ok || source == "" || !knownSource(source) {
			return nil, fmt.Errorf("invalid grant %q: unknown source", g)
		}
		if rest == "*" {
			acc.SourceAll[source] = true
			continue
		}
		if !strings.HasPrefix(rest, "/") || strings.ContainsAny(rest, "\t\r\n\\") {
			return nil, fmt.Errorf("invalid grant %q", g)
		}
		trimmed := strings.TrimPrefix(rest, "/")
		if trimmed == "" || trimmed == "*" || strings.HasSuffix(trimmed, "/") {
			return nil, fmt.Errorf("invalid grant %q: use source:* for the whole source", g)
		}
		for _, seg := range strings.Split(trimmed, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return nil, fmt.Errorf("invalid grant %q: bad path segment", g)
			}
		}
		if w, ok := strings.CutSuffix(trimmed, "*"); ok {
			acc.Wildcards[source] = append(acc.Wildcards[source], w)
			continue
		}
		acc.Prefixes[source] = append(acc.Prefixes[source], trimmed)
	}
	return acc, nil
}

func loadRBAC(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg rbacConfig
	if err := dec.Decode(&cfg); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing data")
	}

	store := &rbacStore{
		users:      map[string]*rbacUser{},
		tokenUsers: map[string]string{},
	}
	// Fixed dummy hash so unknown usernames still pay PBKDF2 cost.
	dummy, err := makePasswordHash("logvault-dummy-password")
	if err != nil {
		return err
	}
	store.dummyHash, _ = parsePasswordHash(dummy)

	groupAccess := map[string]*Access{}
	for gname, g := range cfg.Groups {
		if gname == "" {
			return errors.New("group name is required")
		}
		acc, err := parseGrants(g.Allow)
		if err != nil {
			return fmt.Errorf("group %q: %w", gname, err)
		}
		groupAccess[gname] = acc
	}

	for uname, u := range cfg.Users {
		if uname == "" {
			return errors.New("username is required")
		}
		ph, err := parsePasswordHash(u.PasswordHash)
		if err != nil {
			return fmt.Errorf("user %q: %w", uname, err)
		}
		acc, err := parseGrants(u.Allow)
		if err != nil {
			return fmt.Errorf("user %q: %w", uname, err)
		}
		for _, gname := range u.Groups {
			ga, ok := groupAccess[gname]
			if !ok {
				return fmt.Errorf("user %q: unknown group %q", uname, gname)
			}
			mergeAccess(acc, ga)
		}
		for _, tok := range u.Tokens {
			if strings.TrimSpace(tok.Name) == "" {
				return fmt.Errorf("user %q: token name is required", uname)
			}
			h := strings.ToLower(strings.TrimSpace(tok.SHA256))
			hb, err := hex.DecodeString(h)
			if err != nil || len(hb) != 32 {
				return fmt.Errorf("user %q token %q: sha256 must be 64 hex characters", uname, tok.Name)
			}
			if _, dup := store.tokenUsers[h]; dup {
				return fmt.Errorf("duplicate token hash for user %q", uname)
			}
			store.tokenUsers[h] = uname
		}
		store.users[uname] = &rbacUser{name: uname, passwordHash: ph, access: acc}
	}
	rbac = store
	return nil
}

// localGrantWarnings lists granted local folders that can't match anything.
func localGrantWarnings() []string {
	var out []string
	for _, u := range rbac.users {
		for _, g := range u.access.Prefixes[localSource] {
			canon, _, err := resolveLocalAuthorized(g, allowAllAccess, false)
			switch {
			case err != nil:
				out = append(out, fmt.Sprintf("user %q: granted folder %q: %v", u.name, g, err))
			case canon != g:
				out = append(out, fmt.Sprintf("user %q: granted folder %q is a symlink; grant its target %q instead", u.name, g, canon))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *rbacStore) verifyLogin(username, password string) *rbacUser {
	if s == nil {
		return nil
	}
	u := s.users[username]
	if u == nil {
		s.dummyHash.verify(password)
		return nil
	}
	if !u.passwordHash.verify(password) {
		return nil
	}
	return u
}

func (s *rbacStore) tokenUser(token string) *rbacUser {
	if s == nil || token == "" {
		return nil
	}
	h := sha256.Sum256([]byte(token))
	uname, ok := s.tokenUsers[hex.EncodeToString(h[:])]
	if !ok {
		return nil
	}
	return s.users[uname]
}

func (s *rbacStore) hasUser(username string) *rbacUser {
	if s == nil {
		return nil
	}
	return s.users[username]
}

func newScopeAccess(source, prefix string) *Access {
	acc := &Access{SourceAll: map[string]bool{}, Prefixes: map[string][]string{}}
	if prefix == "" {
		acc.SourceAll[source] = true
		return acc
	}
	acc.Prefixes[source] = []string{prefix}
	return acc
}

// ── CLI helpers ──────────────────────────────────────────────────────────────

func runHashPassword() {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(line) == 0 {
		fmt.Fprintln(os.Stderr, "Read password from stdin")
		os.Exit(1)
	}
	pass := strings.TrimRight(line, "\r\n")
	if pass == "" {
		fmt.Fprintln(os.Stderr, "Password must not be empty")
		os.Exit(1)
	}
	h, err := makePasswordHash(pass)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(h)
}

func runNewToken() {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(token))
	fmt.Printf("token: %s\nsha256: %s\n", token, hex.EncodeToString(h[:]))
}

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ThomasBudiarjo/tuntasalkitab-api/internal/rounds"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/api/idtoken"
)

func testServer(t *testing.T) (*server, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// Simulate the current website's schema and data before API startup.
	if _, err := db.Exec(schemaSQL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (google_id,email,name) VALUES ('google-123','old@example.com','Old'),('another','other@example.com','Other')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO reading_progress(user_id,day_of_year,completed,completed_at) VALUES (1,12,1,'2025-02-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	s := newServer(db, "web-client", []byte("12345678901234567890123456789012"))
	s.verifyGoogle = func(_ context.Context, token, audience string) (*idtoken.Payload, error) {
		if token != "valid" || audience != "web-client" {
			return nil, sql.ErrNoRows
		}
		return &idtoken.Payload{Subject: "google-123", Issuer: "https://accounts.google.com", Audience: audience, Expires: time.Now().Add(time.Hour).Unix(), Claims: map[string]any{"email": "new@example.com", "name": "New"}}, nil
	}
	return s, db
}

func request(s *server, method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	return w
}

func TestAuthAndProgressSync(t *testing.T) {
	s, db := testServer(t)
	if w := request(s, "GET", "/api/v1/progress?since=0", "", ""); w.Code != 401 {
		t.Fatalf("unauthenticated: %d", w.Code)
	}
	if w := request(s, "POST", "/api/v1/auth/google", `{"idToken":"invalid"}`, ""); w.Code != 401 {
		t.Fatalf("invalid Google token: %d", w.Code)
	}
	w := request(s, "POST", "/api/v1/auth/google", `{"idToken":"valid"}`, "")
	if w.Code != 200 {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	var auth struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		User         user   `json:"user"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}
	if auth.User.ID != 1 || auth.User.Email != "new@example.com" {
		t.Fatalf("did not reuse website account: %+v", auth.User)
	}
	w = request(s, "GET", "/api/v1/progress?since=0", "", auth.AccessToken)
	var snapshot progressResponse
	if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || snapshot.Items[0].Day != 12 || !snapshot.Items[0].Completed || snapshot.Items[0].UpdatedAt != snapshot.ServerTime {
		t.Fatalf("snapshot: %+v", snapshot)
	}
	// With no modification column the device's pending intent wins when pushed,
	// even if its timestamp predates the existing website value.
	w = request(s, "POST", "/api/v1/progress", `{"items":[{"dayOfYear":12,"completed":false,"updatedAt":1738367999999},{"dayOfYear":25,"completed":true,"updatedAt":1738368000100}]}`, auth.AccessToken)
	if w.Code != 200 {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}
	var echo progressResponse
	json.Unmarshal(w.Body.Bytes(), &echo)
	if len(echo.Items) != 2 || echo.Items[0].Completed || !echo.Items[1].Completed || echo.Items[0].UpdatedAt != echo.ServerTime {
		t.Fatalf("push echo: %+v", echo)
	}
	var completed int
	var completedAt sql.NullString
	if err := db.QueryRow(`SELECT completed,completed_at FROM reading_progress WHERE user_id=1 AND day_of_year=12`).Scan(&completed, &completedAt); err != nil || completed != 0 || completedAt.Valid {
		t.Fatalf("uncheck not persisted: completed=%d at=%v err=%v", completed, completedAt, err)
	}
	if w := request(s, "GET", "/api/v1/progress?since=1", "", auth.AccessToken); w.Code != 400 {
		t.Fatalf("nonzero delta accepted: %d", w.Code)
	}
	// Web uncheck clears completed_at. The API must still return that false row.
	if _, err := db.Exec(`INSERT INTO reading_progress(user_id,day_of_year,completed,completed_at) VALUES(1,12,1,CURRENT_TIMESTAMP) ON CONFLICT(user_id,day_of_year) DO UPDATE SET completed=excluded.completed,completed_at=excluded.completed_at`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO reading_progress(user_id,day_of_year,completed,completed_at) VALUES(1,12,0,NULL) ON CONFLICT(user_id,day_of_year) DO UPDATE SET completed=excluded.completed,completed_at=excluded.completed_at`); err != nil {
		t.Fatal(err)
	}
	w = request(s, "GET", "/api/v1/progress?since=0", "", auth.AccessToken)
	json.Unmarshal(w.Body.Bytes(), &snapshot)
	if snapshot.Items[0].Completed || snapshot.Items[0].UpdatedAt <= 0 {
		t.Fatalf("web uncheck not synced: %s", w.Body)
	}
	// The only tables are the website's tables (and SQLite sequence).
	var extra int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT IN ('users','reading_progress','api_tokens','reading_rounds','reading_archives','archived_days','sqlite_sequence')`).Scan(&extra); err != nil || extra != 0 {
		t.Fatalf("extra tables: %d %v", extra, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('reading_progress') WHERE name='updated_at'`).Scan(&extra); err != nil || extra != 0 {
		t.Fatalf("schema changed: %d %v", extra, err)
	}
	if _, err := db.Exec(`INSERT INTO reading_progress(user_id,day_of_year,completed,completed_at) VALUES(1,30,0,NULL)`); err != nil {
		t.Fatal(err)
	}
	w = request(s, "GET", "/api/v1/progress?since=0", "", auth.AccessToken)
	json.Unmarshal(w.Body.Bytes(), &snapshot)
	if len(snapshot.Items) != 3 || snapshot.Items[2].UpdatedAt <= 0 {
		t.Fatalf("web insert missing: %s", w.Body)
	}
	// No cross-account reads.
	if _, err := db.Exec(`INSERT INTO reading_progress(user_id,day_of_year,completed) VALUES(2,77,1)`); err != nil {
		t.Fatal(err)
	}
	w = request(s, "GET", "/api/v1/progress?since=0", "", auth.AccessToken)
	json.Unmarshal(w.Body.Bytes(), &snapshot)
	if len(snapshot.Items) != 3 {
		t.Fatalf("leaked other user: %s", w.Body)
	}
	w = request(s, "POST", "/api/v1/auth/refresh", `{"refreshToken":"`+auth.RefreshToken+`"}`, "")
	if w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}
	var next struct {
		RefreshToken string `json:"refreshToken"`
	}
	json.Unmarshal(w.Body.Bytes(), &next)
	if next.RefreshToken == auth.RefreshToken || next.RefreshToken == "" {
		t.Fatal("refresh not rotated")
	}
	oldClaims, newClaims := &refreshClaims{}, &refreshClaims{}
	for _, pair := range []struct {
		token  string
		claims *refreshClaims
	}{{auth.RefreshToken, oldClaims}, {next.RefreshToken, newClaims}} {
		if _, err := jwt.ParseWithClaims(pair.token, pair.claims, func(*jwt.Token) (any, error) { return s.secret, nil }, jwt.WithValidMethods([]string{"HS256"})); err != nil {
			t.Fatal(err)
		}
	}
	if !oldClaims.ExpiresAt.Time.Equal(newClaims.ExpiresAt.Time) {
		t.Fatal("refresh extended original expiry")
	}
	// Stateless refresh tokens cannot be invalidated after use.
	if w := request(s, "POST", "/api/v1/auth/refresh", `{"refreshToken":"`+auth.RefreshToken+`"}`, ""); w.Code != 200 {
		t.Fatalf("stateless refresh replay: %d", w.Code)
	}
	if w := request(s, "POST", "/api/v1/auth/refresh", `{"refreshToken":"`+auth.AccessToken+`"}`, ""); w.Code != 401 {
		t.Fatalf("access token used for refresh: %d", w.Code)
	}
	if w := request(s, "GET", "/api/v1/progress?since=0", "", auth.RefreshToken); w.Code != 401 {
		t.Fatalf("refresh token used as access: %d", w.Code)
	}
}

func TestPushKeepsCheckTimes(t *testing.T) {
	s, db := testServer(t)
	w := request(s, "POST", "/api/v1/auth/google", `{"idToken":"valid"}`, "")
	var auth struct{ AccessToken string }
	if err := json.Unmarshal(w.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}
	push := func(items string) {
		t.Helper()
		if w := request(s, "POST", "/api/v1/progress", `{"items":[`+items+`]}`, auth.AccessToken); w.Code != 200 {
			t.Fatalf("push: %d %s", w.Code, w.Body)
		}
	}
	stored := func(day int) string {
		t.Helper()
		var at string
		if err := db.QueryRow(`SELECT COALESCE(CAST(completed_at AS TEXT),'') FROM reading_progress WHERE user_id=1 AND day_of_year=?`, day).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	want := func(day int, at string) {
		t.Helper()
		if got := stored(day); got != at {
			t.Errorf("day %d: stored %q, want %q", day, got, at)
		}
	}
	start := time.Now().UTC().Truncate(time.Second)

	// A new check keeps the device's time. Signing in again resends every
	// checked day, which must not move dates that are already stored.
	push(`{"dayOfYear":12,"completed":true,"updatedAt":1790000000000},{"dayOfYear":25,"completed":true,"updatedAt":1772368245999}`)
	want(12, "2025-02-01 00:00:00")
	want(25, "2026-03-01 12:30:45")
	push(`{"dayOfYear":25,"completed":true,"updatedAt":1790000000000}`)
	want(25, "2026-03-01 12:30:45")

	// Unchecking clears the time, so checking again is a new check.
	push(`{"dayOfYear":25,"completed":false,"updatedAt":1775000000000}`)
	want(25, "")
	push(`{"dayOfYear":25,"completed":true,"updatedAt":1775046645000}`)
	want(25, "2026-04-01 12:30:45")

	// A device clock that is clearly wrong falls back to the server's time.
	push(`{"dayOfYear":40,"completed":true,"updatedAt":1},{"dayOfYear":41,"completed":true,"updatedAt":9999999999999}`)
	for _, day := range []int{40, 41} {
		at, err := time.Parse("2006-01-02 15:04:05", stored(day))
		if err != nil || at.Before(start) || at.After(time.Now().UTC()) {
			t.Errorf("day %d: stored %q, want the current time (%v)", day, stored(day), err)
		}
	}
}

func TestValidationAndPlan(t *testing.T) {
	s, _ := testServer(t)
	w := request(s, "POST", "/api/v1/auth/google", `{"idToken":"valid"}`, "")
	var auth struct {
		AccessToken string `json:"accessToken"`
	}
	json.Unmarshal(w.Body.Bytes(), &auth)
	for _, body := range []string{`{"items":[{"dayOfYear":366,"completed":true,"updatedAt":1}]}`, `{"items":[{"dayOfYear":1,"completed":true,"updatedAt":1},{"dayOfYear":1,"completed":false,"updatedAt":2}]}`, `{"items":[{"dayOfYear":1,"completed":true,"updatedAt":0}]}`} {
		if w := request(s, "POST", "/api/v1/progress", body, auth.AccessToken); w.Code != 400 {
			t.Fatalf("accepted %s: %d", body, w.Code)
		}
	}
	if w := request(s, "GET", "/api/v1/progress?since=-1", "", auth.AccessToken); w.Code != 400 {
		t.Fatalf("negative cursor: %d", w.Code)
	}
	w = request(s, "GET", "/api/v1/plan", "", "")
	if w.Code != 200 || w.Header().Get("ETag") == "" {
		t.Fatalf("plan: %d", w.Code)
	}
	var plan struct {
		Days map[string]string `json:"days"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Days) != 365 || plan.Days["1"] == "" {
		t.Fatalf("plan incomplete: %d", len(plan.Days))
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/plan", nil)
	r.Header.Set("If-None-Match", w.Header().Get("ETag"))
	cached := httptest.NewRecorder()
	s.routes().ServeHTTP(cached, r)
	if cached.Code != 304 || cached.Body.Len() != 0 {
		t.Fatalf("plan cache: %d %s", cached.Code, cached.Body)
	}
}

func TestRoundsAndOfflineProgress(t *testing.T) {
	s, _ := testServer(t)
	w := request(s, "POST", "/api/v1/auth/google", `{"idToken":"valid"}`, "")
	var auth struct{ AccessToken, RefreshToken string }
	if err := json.Unmarshal(w.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", auth.RefreshToken} {
		checkRoundsDenied(t, s, token)
	}
	load := func() rounds.History {
		t.Helper()
		w := request(s, "GET", "/api/v1/rounds", "", auth.AccessToken)
		var h rounds.History
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &h) != nil {
			t.Fatalf("history: %d %s", w.Code, w.Body)
		}
		return h
	}
	switchRound := func(action, body string, want int) {
		t.Helper()
		w := request(s, "POST", "/api/v1/rounds/"+action, body, auth.AccessToken)
		if w.Code != want || (want == 204 && w.Body.Len() != 0) {
			t.Fatalf("%s %s: got %d %s, want %d", action, body, w.Code, w.Body, want)
		}
	}
	if h := load(); h.Version != 0 || h.Completed != 1 || h.Name == "" || h.Archives == nil || len(h.Archives) != 0 {
		t.Fatalf("initial: %+v", h)
	}
	switchRound("start", `{"name":"First"}`, 400)
	switchRound("start", `{"version":0,"name":" "}`, 400)
	switchRound("start", `{"version":0,"name":"First","restoreId":1}`, 400)
	switchRound("restore", `{"version":0,"name":"First"}`, 400)
	switchRound("restore", `{"version":0,"name":"First","restoreId":-1}`, 400)
	switchRound("restore", `{"version":0,"name":"First","restoreId":99}`, 409)
	switchRound("start", `{"version":0,"name":"First"}`, 204)
	h := load()
	if h.Version <= 0 || h.Completed != 0 || len(h.Archives) != 1 {
		t.Fatalf("after start: %+v", h)
	}
	a := h.Archives[0]
	if a.Name != "First" || a.ArchivedAt != h.Version || len(a.Days) != 1 || a.Days[0].Day != 12 || a.Days[0].CompletedAt == "" {
		t.Fatalf("archive: %+v", a)
	}
	switchRound("restore", fmt.Sprintf(`{"version":0,"name":"Second","restoreId":%d}`, a.ID), 409)
	switchRound("restore", fmt.Sprintf(`{"version":%d,"name":"Second","restoreId":%d}`, h.Version, a.ID), 204)
	restored := load()
	if restored.Version <= h.Version || restored.Name != "First" || restored.Completed != 1 || len(restored.Archives) != 0 {
		t.Fatalf("after restore: %+v", restored)
	}
	// Even a fast clock cannot move pending edits across a start or restore.
	for _, prefix := range []string{"", fmt.Sprintf(`"roundVersion":%d,`, h.Version)} {
		body := `{` + prefix + `"items":[{"dayOfYear":12,"completed":false,"updatedAt":9999999999999},{"dayOfYear":15,"completed":true,"updatedAt":9999999999999}]}`
		if w := request(s, "POST", "/api/v1/progress", body, auth.AccessToken); w.Code != 409 {
			t.Errorf("stale push: %d %s", w.Code, w.Body)
		}
	}
	w = request(s, "GET", "/api/v1/progress", "", auth.AccessToken)
	var latest struct {
		RoundVersion int64 `json:"roundVersion"`
	}
	if json.Unmarshal(w.Body.Bytes(), &latest) != nil || latest.RoundVersion != restored.Version {
		t.Fatalf("snapshot version: %s", w.Body)
	}
	// A slow clock is fine for edits made against the current snapshot.
	body := fmt.Sprintf(`{"roundVersion":%d,"items":[{"dayOfYear":22,"completed":true,"updatedAt":1}]}`, latest.RoundVersion)
	w = request(s, "POST", "/api/v1/progress", body, auth.AccessToken)
	var echo progressResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &echo) != nil || echo.ServerTime <= 0 || len(echo.Items) != 1 ||
		echo.Items[0] != (progress{22, true, echo.ServerTime}) {
		t.Fatalf("echo: %d %s", w.Code, w.Body)
	}
	w = request(s, "GET", "/api/v1/progress?since=0", "", auth.AccessToken)
	var snapshot progressResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &snapshot) != nil || len(snapshot.Items) != 2 ||
		snapshot.Items[0].Day != 12 || !snapshot.Items[0].Completed || snapshot.Items[1].Day != 22 || !snapshot.Items[1].Completed {
		t.Fatalf("snapshot: %d %s", w.Code, w.Body)
	}
}

func checkRoundsDenied(t *testing.T, s *server, token string) {
	t.Helper()
	for _, endpoint := range []struct{ method, path string }{{"GET", "/rounds"}, {"POST", "/rounds/start"}, {"POST", "/rounds/restore"}} {
		if w := request(s, endpoint.method, "/api/v1"+endpoint.path, "", token); w.Code != 401 {
			t.Fatalf("%s: got %d, want 401", endpoint.path, w.Code)
		}
	}
}

func TestLocalSQLiteBootstrap(t *testing.T) {
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("TURSO_AUTH_TOKEN", "")
	t.Setenv("DATABASE_PATH", filepath.Join(t.TempDir(), "local.db"))
	for i := 0; i < 2; i++ {
		db, err := openDB()
		if err != nil {
			t.Fatal(err)
		}
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('users','reading_progress','api_tokens','reading_rounds','reading_archives','archived_days')`).Scan(&count); err != nil || count != 6 {
			t.Fatalf("schema bootstrap: count=%d err=%v", count, err)
		}
		db.Close()
	}
}

func TestPersonalAPITokenAndCORS(t *testing.T) {
	s, db := testServer(t)

	rawToken := "ta_" + strings.Repeat("ab", 32)
	sum := sha256.Sum256([]byte(rawToken))
	hash := hex.EncodeToString(sum[:])

	if _, err := db.Exec(`INSERT INTO api_tokens (user_id, name, token_prefix, token_hash) VALUES (1, 'Dashboard', ?, ?)`, rawToken[:11], hash); err != nil {
		t.Fatal(err)
	}

	checkRoundsDenied(t, s, rawToken)

	// Unknown or malformed ta_ tokens are rejected.
	for _, bad := range []string{"ta_short", "ta_" + strings.Repeat("cd", 32)} {
		if w := request(s, "GET", "/api/v1/me", "", bad); w.Code != 401 {
			t.Fatalf("bad token %q: status %d, want 401", bad, w.Code)
		}
	}

	// GET /api/v1/me returns authenticated user profile and CORS headers.
	w := request(s, "GET", "/api/v1/me", "", rawToken)
	if w.Code != 200 {
		t.Fatalf("GET /api/v1/me: %d %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("CORS Allow-Origin = %q, want *", got)
	}
	var me user
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.ID != 1 || me.Email != "old@example.com" || me.Name != "Old" {
		t.Fatalf("unexpected /me: %+v", me)
	}

	// last_used_at should be recorded.
	var lastUsed sql.NullString
	if err := db.QueryRow(`SELECT last_used_at FROM api_tokens WHERE token_hash = ?`, hash).Scan(&lastUsed); err != nil || !lastUsed.Valid || lastUsed.String == "" {
		t.Fatalf("last_used_at not updated: %v err=%v", lastUsed, err)
	}

	// Read and write progress with personal API token.
	w = request(s, "GET", "/api/v1/progress?since=0", "", rawToken)
	if w.Code != 200 {
		t.Fatalf("GET /api/v1/progress: %d %s", w.Code, w.Body)
	}
	var snapshot progressResponse
	if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || snapshot.Items[0].Day != 12 || !snapshot.Items[0].Completed {
		t.Fatalf("unexpected progress snapshot: %+v", snapshot)
	}

	w = request(s, "POST", "/api/v1/progress", `{"items":[{"dayOfYear":5,"completed":true,"updatedAt":1738368000100}]}`, rawToken)
	if w.Code != 200 {
		t.Fatalf("POST /api/v1/progress: %d %s", w.Code, w.Body)
	}

	// Revoking the token immediately invalidates it.
	if _, err := db.Exec(`DELETE FROM api_tokens WHERE token_hash = ?`, hash); err != nil {
		t.Fatal(err)
	}
	if w := request(s, "GET", "/api/v1/progress?since=0", "", rawToken); w.Code != 401 {
		t.Fatalf("revoked token accepted: %d", w.Code)
	}

	// CORS preflight OPTIONS succeeds without auth.
	preflight := request(s, http.MethodOptions, "/api/v1/progress", "", "")
	if preflight.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS preflight: %d", preflight.Code)
	}
	if preflight.Header().Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(preflight.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatalf("missing CORS preflight headers: %v", preflight.Header())
	}

	// OpenAPI spec is served publicly with CORS headers.
	spec := request(s, http.MethodGet, "/api/v1/openapi.yaml", "", "")
	if spec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/openapi.yaml: %d", spec.Code)
	}
	if !strings.Contains(spec.Header().Get("Content-Type"), "yaml") || spec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("unexpected openapi headers: %v", spec.Header())
	}
	if !strings.Contains(spec.Body.String(), "openapi: 3.1.0") {
		t.Fatalf("unexpected openapi body")
	}
}

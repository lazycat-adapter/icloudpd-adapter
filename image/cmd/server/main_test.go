package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func newTestApp(t *testing.T, upstreamURL string) *App {
	t.Helper()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	homeMount := filepath.Join(tmp, "home")
	_ = os.MkdirAll(filepath.Join(homeMount, "Pictures", "iCloud"), 0o755)
	_ = os.MkdirAll(filepath.Join(homeMount, ".hidden"), 0o755)
	_ = os.MkdirAll(filepath.Join(dataDir, "cookies"), 0o700)
	return &App{
		dataDir:     dataDir,
		homeMount:   homeMount,
		cookieDir:   filepath.Join(dataDir, "cookies"),
		configPath:  filepath.Join(dataDir, "config.json"),
		icloudpdBin: "/bin/true",
		upstreamURL: upstreamURL,
		version:     "1.36.2",
		httpClient:  &http.Client{},
		cfg:         defaultConfig(homeMount),
	}
}

func TestBuildArgs(t *testing.T) {
	app := newTestApp(t, "http://127.0.0.1:8080")
	cfg := defaultConfig(app.homeMount)
	cfg.Username = "alice@icloud.com"
	cfg.Domain = "cn"
	cfg.Album = "Favorites"
	cfg.AdpWebAccess = true
	cfg.SkipVideos = true
	cfg.KeepUnicode = true
	cfg.Recent = 50
	cfg.ExtraArgs = `--exclude-filename "*.tmp"`

	args, err := app.buildArgs(cfg)
	if err != nil {
		t.Fatalf("buildArgs error: %v", err)
	}
	for _, want := range []string{
		"--username", "alice@icloud.com",
		"--domain", "cn",
		"--password-provider", "webui",
		"--mfa-provider", "webui",
		"--webui-api",
		"--webui-host", "127.0.0.1",
		"--watch-with-interval", "3600",
		"--album", "Favorites",
		"--recent", "50",
		"--skip-videos",
		"--keep-unicode-in-filenames",
		"--adp-web-access",
		"--exclude-filename", "*.tmp",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("missing arg %q in %v", want, args)
		}
	}
	if slices.Contains(args, "--threads-num") {
		t.Errorf("deprecated --threads-num flag should not be passed: %v", args)
	}
}

func TestLogErrorTracking(t *testing.T) {
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "waiting"})
		case "/password":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockUpstream.Close()

	app := newTestApp(t, mockUpstream.URL)
	srv := httptest.NewServer(app.handler())
	defer srv.Close()

	app.observeLogLine("2026-12-23 15:01:20 ERROR    Apple iCloud setup is not complete. Please log into https://icloud.com/ to manually finish setting up your iCloud service (AUTHENTICATION_FAILED)")
	app.observeLogLine("2026-12-23 15:01:20 ERROR    library exception: Apple iCloud setup is not complete.")
	app.observeLogLine("2026-12-23 15:01:20 ERROR    Error processing user alice@test.com, continuing with next user...")

	resp, err := http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state failed: %v", err)
	}
	var st struct {
		LastLogError string `json:"last_log_error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatalf("decode state failed: %v", err)
	}
	if !strings.Contains(st.LastLogError, "Apple iCloud setup is not complete") {
		t.Fatalf("expected specific error preserved, got %q", st.LastLogError)
	}

	app.observeLogLine("2026-12-23 15:05:00 INFO     Looking up all photos...")
	app.mu.Lock()
	afterProgress := app.lastLogError
	app.mu.Unlock()
	if afterProgress != "" {
		t.Fatalf("expected progress marker to clear lastLogError, got %q", afterProgress)
	}

	app.observeLogLine("2026-12-23 15:06:00 INFO     Apple iCloud is temporary refusing to serve icloudpd")
	app.mu.Lock()
	rateLimited := app.lastLogError
	app.mu.Unlock()
	if !strings.Contains(rateLimited, "temporary refusing") {
		t.Fatalf("expected rate limit captured, got %q", rateLimited)
	}

	_, _ = http.Post(srv.URL+"/api/auth/password", "application/json", strings.NewReader(`{"password":"pw123"}`))
	app.mu.Lock()
	afterPass := app.lastLogError
	app.mu.Unlock()
	if afterPass != "" {
		t.Fatalf("expected password submit to clear lastLogError, got %q", afterPass)
	}
}

func TestValidateDirectoryAndExtraArgs(t *testing.T) {
	app := newTestApp(t, "http://127.0.0.1:8080")

	if _, err := app.validateDirectory("/etc/passwd"); err == nil {
		t.Error("expected /etc/passwd to be rejected")
	}
	if _, err := app.validateDirectory(filepath.Join(app.homeMount, "..", "escape")); err == nil {
		t.Error("expected traversal path to be rejected")
	}
	if _, err := app.validateDirectory(filepath.Join(app.homeMount, "Pictures", "iCloud")); err != nil {
		t.Errorf("expected valid home path, got %v", err)
	}
	if _, err := tokenizeExtraArgs("--verbose; rm -rf /"); err == nil {
		t.Error("expected shell injection to be rejected")
	}
	if _, err := tokenizeExtraArgs("--password secret"); err == nil {
		t.Error("expected plaintext password flag to be rejected")
	}
}

func TestHTTPHandlersAndUpstreamBridge(t *testing.T) {
	var gotPass, gotCode string
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "need_mfa"})
		case "/password":
			_ = r.ParseForm()
			gotPass = r.FormValue("password")
			w.WriteHeader(http.StatusOK)
		case "/code":
			_ = r.ParseForm()
			gotCode = r.FormValue("code")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockUpstream.Close()

	app := newTestApp(t, mockUpstream.URL)
	srv := httptest.NewServer(app.handler())
	defer srv.Close()

	// Health
	resp, err := http.Get(srv.URL + "/health")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("health failed: status=%v err=%v", resp, err)
	}

	// Dir traversal rejected
	resp, _ = http.Get(srv.URL + "/api/dirs?path=/etc")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for /etc, got %d", resp.StatusCode)
	}

	// Valid dir listing hides dotfiles
	resp, _ = http.Get(srv.URL + "/api/dirs")
	var dirResp struct {
		Dirs []string `json:"dirs"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dirResp)
	if !slices.Equal(dirResp.Dirs, []string{"Pictures"}) {
		t.Fatalf("unexpected dirs: %v", dirResp.Dirs)
	}

	// Save config
	payload := map[string]any{
		"config": map[string]any{
			"username":        "bob@icloud.com",
			"domain":          "com",
			"directory":       filepath.Join(app.homeMount, "Pictures"),
			"watch_interval":  1800,
			"size":            "original",
			"live_photo_size": "original",
		},
		"restart": false,
	}
	buf, _ := json.Marshal(payload)
	resp, err = http.Post(srv.URL+"/api/config", "application/json", bytes.NewReader(buf))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("save config failed: status=%d err=%v", resp.StatusCode, err)
	}

	// Password & 2FA bridge
	_, _ = http.Post(srv.URL+"/api/auth/password", "application/json", strings.NewReader(`{"password":"pw123"}`))
	if gotPass != "pw123" {
		t.Fatalf("expected forwarded password pw123, got %q", gotPass)
	}
	_, _ = http.Post(srv.URL+"/api/auth/code", "application/json", strings.NewReader(`{"code":"123456"}`))
	if gotCode != "123456" {
		t.Fatalf("expected forwarded code 123456, got %q", gotCode)
	}
}

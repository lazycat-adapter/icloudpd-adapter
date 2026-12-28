package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html
var indexHTML []byte

const (
	maxLogLines      = 500
	defaultInterval  = 3600
	defaultThreads   = 5
	defaultFolderFmt = "{:%Y/%m/%d}"
)

type Config struct {
	Username        string `json:"username"`
	Domain          string `json:"domain"`
	Directory       string `json:"directory"`
	WatchInterval   int    `json:"watch_interval"`
	Size            string `json:"size"`
	LivePhotoSize   string `json:"live_photo_size"`
	FolderStructure string `json:"folder_structure"`
	Album           string `json:"album"`
	SkipVideos      bool   `json:"skip_videos"`
	SkipLivePhotos  bool   `json:"skip_live_photos"`
	SkipScreenshots bool   `json:"skip_screenshots"`
	AutoDelete      bool   `json:"auto_delete"`
	SetExifDatetime bool   `json:"set_exif_datetime"`
	KeepUnicode     bool   `json:"keep_unicode"`
	AdpWebAccess    bool   `json:"adp_web_access"`
	AuthOnly        bool   `json:"auth_only"`
	DryRun          bool   `json:"dry_run"`
	Recent          int    `json:"recent"`
	UntilFound      int    `json:"until_found"`
	ThreadsNum      int    `json:"threads_num"`
	LogLevel        string `json:"log_level"`
	ExtraArgs       string `json:"extra_args"`
	AutoStart       bool   `json:"auto_start"`
}

func defaultConfig(homeMount string) Config {
	return Config{
		Domain:          "cn",
		Directory:       filepath.Join(homeMount, "Pictures", "iCloud"),
		WatchInterval:   defaultInterval,
		Size:            "original",
		LivePhotoSize:   "original",
		FolderStructure: defaultFolderFmt,
		KeepUnicode:     true,
		ThreadsNum:      defaultThreads,
		LogLevel:        "info",
		AutoStart:       true,
	}
}

type LogRing struct {
	mu    sync.Mutex
	lines []string
}

func (r *LogRing) Add(line string) {
	ts := time.Now().Format("2006-01-02 15:04:05")
	entry := fmt.Sprintf("[%s] %s", ts, line)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) >= maxLogLines {
		copy(r.lines, r.lines[1:])
		r.lines[len(r.lines)-1] = entry
		return
	}
	r.lines = append(r.lines, entry)
}

func (r *LogRing) Snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.lines))
	copy(out, r.lines)
	return out
}

func (r *LogRing) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = nil
}

type App struct {
	dataDir     string
	homeMount   string
	cookieDir   string
	configPath  string
	icloudpdBin string
	upstreamURL string
	version     string
	httpClient  *http.Client

	mu                 sync.Mutex
	cfg                Config
	running            bool
	pid                int
	cmd                *exec.Cmd
	lastErr            string
	lastLogError       string
	pendingDomainSwitch string
	domainAutoSwitched bool
	exitCode           *int
	started            time.Time
	stopping           bool

	logs LogRing
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func newApp() *App {
	dataDir := filepath.Clean(envOr("DATA_DIR", "/data"))
	homeMount := filepath.Clean(envOr("HOME_MOUNT", "/mnt/home"))
	bin := envOr("ICLOUDPD_BIN", "/app/icloudpd")
	upstream := strings.TrimRight(envOr("UPSTREAM_WEBUI_URL", "http://127.0.0.1:8080"), "/")
	ver := envOr("ICLOUDPD_VERSION", "")

	app := &App{
		dataDir:     dataDir,
		homeMount:   homeMount,
		cookieDir:   filepath.Join(dataDir, "cookies"),
		configPath:  filepath.Join(dataDir, "config.json"),
		icloudpdBin: bin,
		upstreamURL: upstream,
		version:     ver,
		httpClient:  &http.Client{Timeout: 1500 * time.Millisecond},
		cfg:         defaultConfig(homeMount),
	}
	if app.version == "" {
		app.version = app.detectVersion()
	}
	_ = os.MkdirAll(app.dataDir, 0o755)
	_ = os.MkdirAll(app.cookieDir, 0o700)
	if err := app.loadConfig(); err != nil {
		app.logs.Add("读取配置文件失败，已回退默认配置: " + err.Error())
	}
	return app
}

func (a *App) detectVersion() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, a.icloudpdBin, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (a *App) loadConfig() error {
	raw, err := os.ReadFile(a.configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	cfg := defaultConfig(a.homeMount)
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	cfg, err = a.validateConfig(cfg)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.cfg = cfg
	a.mu.Unlock()
	return nil
}

func (a *App) saveConfig(cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := a.configPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.configPath)
}

func isWithinBase(target, base string) bool {
	cleanTarget := filepath.Clean(target)
	cleanBase := filepath.Clean(base)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (a *App) validateDirectory(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = filepath.Join(a.homeMount, "Pictures", "iCloud")
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("保存目录必须是绝对路径（例如 /mnt/home/Pictures/iCloud）")
	}
	clean := filepath.Clean(dir)
	if !isWithinBase(clean, a.homeMount) && !isWithinBase(clean, a.dataDir) {
		return "", fmt.Errorf("保存目录必须位于 %s 或 %s 内", a.homeMount, a.dataDir)
	}
	return clean, nil
}

func tokenizeExtraArgs(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.ContainsAny(raw, ";|&`$><\r\n") {
		return nil, errors.New("附加参数包含不允许的 shell 特殊字符")
	}
	var args []string
	var cur strings.Builder
	var quote rune
	escaped := false
	for _, r := range raw {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '"' || r == '\'' {
			quote = r
			continue
		}
		if r == ' ' || r == '\t' {
			if cur.Len() > 0 {
				args = append(args, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteRune(r)
	}
	if escaped || quote != 0 {
		return nil, errors.New("附加参数引号或转义不完整")
	}
	if cur.Len() > 0 {
		args = append(args, cur.String())
	}
	for _, arg := range args {
		low := strings.ToLower(arg)
		if strings.HasPrefix(low, "--password=") || low == "--password" {
			return nil, errors.New("请勿在附加参数中写入明文密码，使用页面密码输入框提交")
		}
	}
	return args, nil
}

func (a *App) validateConfig(cfg Config) (Config, error) {
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.Domain = strings.ToLower(strings.TrimSpace(cfg.Domain))
	if cfg.Domain == "" {
		cfg.Domain = "cn"
	}
	if cfg.Domain != "cn" && cfg.Domain != "com" {
		return cfg, errors.New("服务器区域仅支持 cn（云上贵州）或 com（国际服务器）")
	}
	dir, err := a.validateDirectory(cfg.Directory)
	if err != nil {
		return cfg, err
	}
	cfg.Directory = dir
	if cfg.WatchInterval < 0 {
		cfg.WatchInterval = 0
	}
	switch cfg.Size {
	case "", "original":
		cfg.Size = "original"
	case "medium", "thumb", "adjusted", "alternative":
	default:
		return cfg, errors.New("不支持的图片尺寸选项")
	}
	switch cfg.LivePhotoSize {
	case "", "original":
		cfg.LivePhotoSize = "original"
	case "medium", "thumb":
	default:
		return cfg, errors.New("不支持的 Live Photo 尺寸选项")
	}
	cfg.FolderStructure = strings.TrimSpace(cfg.FolderStructure)
	if cfg.FolderStructure == "" {
		cfg.FolderStructure = defaultFolderFmt
	}
	cfg.Album = strings.TrimSpace(cfg.Album)
	if cfg.Recent < 0 {
		cfg.Recent = 0
	}
	if cfg.UntilFound < 0 {
		cfg.UntilFound = 0
	}
	if cfg.ThreadsNum <= 0 {
		cfg.ThreadsNum = defaultThreads
	}
	if cfg.ThreadsNum > 32 {
		cfg.ThreadsNum = 32
	}
	switch cfg.LogLevel {
	case "", "info":
		cfg.LogLevel = "info"
	case "debug", "error":
	default:
		return cfg, errors.New("日志级别仅支持 info、debug、error")
	}
	cfg.ExtraArgs = strings.TrimSpace(cfg.ExtraArgs)
	if _, err := tokenizeExtraArgs(cfg.ExtraArgs); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (a *App) buildArgs(cfg Config) ([]string, error) {
	if cfg.Username == "" {
		return nil, errors.New("请先填写 Apple ID（iCloud 邮箱）")
	}
	extra, err := tokenizeExtraArgs(cfg.ExtraArgs)
	if err != nil {
		return nil, err
	}
	args := []string{
		"--username", cfg.Username,
		"--directory", cfg.Directory,
		"--cookie-directory", a.cookieDir,
		"--domain", cfg.Domain,
		"--password-provider", "webui",
		"--mfa-provider", "webui",
		"--webui-api",
		"--webui-host", "127.0.0.1",
		"--no-progress-bar",
		"--size", cfg.Size,
		"--live-photo-size", cfg.LivePhotoSize,
		"--folder-structure", cfg.FolderStructure,
		"--log-level", cfg.LogLevel,
	}
	if cfg.WatchInterval > 0 {
		args = append(args, "--watch-with-interval", strconv.Itoa(cfg.WatchInterval))
	}
	if cfg.Album != "" {
		args = append(args, "--album", cfg.Album)
	}
	if cfg.Recent > 0 {
		args = append(args, "--recent", strconv.Itoa(cfg.Recent))
	}
	if cfg.UntilFound > 0 {
		args = append(args, "--until-found", strconv.Itoa(cfg.UntilFound))
	}
	if cfg.SkipVideos {
		args = append(args, "--skip-videos")
	}
	if cfg.SkipLivePhotos {
		args = append(args, "--skip-live-photos")
	}
	if cfg.SkipScreenshots {
		args = append(args, "--skip-screenshots")
	}
	if cfg.AutoDelete {
		args = append(args, "--auto-delete")
	}
	if cfg.SetExifDatetime {
		args = append(args, "--set-exif-datetime")
	}
	if cfg.KeepUnicode {
		args = append(args, "--keep-unicode-in-filenames")
	}
	if cfg.AdpWebAccess {
		args = append(args, "--adp-web-access")
	}
	if cfg.AuthOnly {
		args = append(args, "--auth-only")
	}
	if cfg.DryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, extra...)
	return args, nil
}

func detectRequiredDomain(line string) string {
	low := strings.ToLower(line)
	if !strings.Contains(low, "apple insists on using") {
		return ""
	}
	if strings.Contains(low, "icloud.com.cn") {
		return "cn"
	}
	if strings.Contains(low, "icloud.com") {
		return "com"
	}
	return ""
}

func domainLabel(domain string) string {
	switch domain {
	case "cn":
		return "云上贵州（cn）"
	case "com":
		return "国际服务器（com）"
	default:
		return domain
	}
}

func (a *App) clearCookieFiles() (int, error) {
	entries, err := os.ReadDir(a.cookieDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	removed := 0
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(a.cookieDir, e.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

func (a *App) startProcess() error {
	return a.startProcessWithNotice("")
}

func (a *App) startProcessWithNotice(notice string) error {
	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return errors.New("同步任务已在运行中")
	}
	cfg := a.cfg
	args, err := a.buildArgs(cfg)
	if err != nil {
		a.mu.Unlock()
		return err
	}
	if err := os.MkdirAll(cfg.Directory, 0o755); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("创建保存目录失败: %w", err)
	}
	if err := os.MkdirAll(a.cookieDir, 0o700); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("创建 Cookie 目录失败: %w", err)
	}

	cmd := exec.Command(a.icloudpdBin, args...)
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		a.mu.Unlock()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		a.mu.Unlock()
		return err
	}
	if err := cmd.Start(); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("启动 icloudpd 失败: %w", err)
	}

	a.cmd = cmd
	a.running = true
	a.pid = cmd.Process.Pid
	a.lastErr = ""
	a.lastLogError = notice
	a.pendingDomainSwitch = ""
	a.exitCode = nil
	a.started = time.Now()
	a.stopping = false
	a.mu.Unlock()

	a.logs.Add(fmt.Sprintf("已启动 icloudpd (PID %d)，区域=%s，目录=%s，间隔=%ds", cmd.Process.Pid, cfg.Domain, cfg.Directory, cfg.WatchInterval))

	var wg sync.WaitGroup
	wg.Add(2)
	go a.streamOutput(stdout, "", &wg)
	go a.streamOutput(stderr, "", &wg)
	go a.waitProcess(cmd, &wg)
	return nil
}

func (a *App) observeLogLine(line string) {
	if line == "" {
		return
	}
	for _, marker := range []string{
		"Looking up all photos",
		"Downloading ",
		"All photos have been downloaded",
		"Two-factor authentication",
		"Successfully authenticated",
	} {
		if strings.Contains(line, marker) {
			a.mu.Lock()
			a.lastLogError = ""
			a.domainAutoSwitched = false
			a.pendingDomainSwitch = ""
			a.mu.Unlock()
			return
		}
	}

	if target := detectRequiredDomain(line); target != "" {
		msg := strings.TrimSpace(line)
		a.mu.Lock()
		a.lastLogError = msg
		if target != a.cfg.Domain && !a.domainAutoSwitched {
			a.pendingDomainSwitch = target
		}
		a.mu.Unlock()
		return
	}

	var msg string
	if idx := strings.Index(line, " ERROR "); idx >= 0 {
		msg = strings.TrimSpace(line[idx+len(" ERROR "):])
	} else if strings.Contains(line, "Apple iCloud is temporary refusing to serve icloudpd") {
		msg = strings.TrimSpace(line)
	} else if strings.Contains(line, "PyiCloud") && strings.Contains(line, "Exception:") {
		msg = strings.TrimSpace(line)
	} else {
		return
	}
	if msg == "" {
		return
	}
	isGeneric := strings.HasPrefix(msg, "Error processing user ") || strings.HasPrefix(msg, "library exception:")
	a.mu.Lock()
	if !isGeneric || a.lastLogError == "" {
		a.lastLogError = msg
	}
	a.mu.Unlock()
}

func (a *App) streamOutput(r io.Reader, prefix string, wg *sync.WaitGroup) {
	if wg != nil {
		defer wg.Done()
	}
	scanner := bufio.NewScanner(r)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 512*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		a.observeLogLine(line)
		if prefix != "" {
			a.logs.Add(prefix + line)
		} else {
			a.logs.Add(line)
		}
	}
}

func (a *App) waitProcess(cmd *exec.Cmd, wg *sync.WaitGroup) {
	if wg != nil {
		wg.Wait()
	}
	err := cmd.Wait()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	a.mu.Lock()
	wasStopping := a.stopping
	switchTo := a.pendingDomainSwitch
	alreadySwitched := a.domainAutoSwitched
	curDomain := a.cfg.Domain
	logErr := a.lastLogError
	a.pendingDomainSwitch = ""
	a.running = false
	a.pid = 0
	a.cmd = nil
	a.stopping = false
	a.exitCode = &code

	if !wasStopping && switchTo != "" && switchTo != curDomain && !alreadySwitched {
		a.domainAutoSwitched = true
		a.cfg.Domain = switchTo
		a.lastErr = ""
		newCfg := a.cfg
		a.mu.Unlock()

		if saveErr := a.saveConfig(newCfg); saveErr != nil {
			a.logs.Add(fmt.Sprintf("自动切换区域后保存配置失败: %v", saveErr))
		}
		removed, clearErr := a.clearCookieFiles()
		if clearErr != nil {
			a.logs.Add(fmt.Sprintf("自动切换区域后清除旧 Cookie 失败: %v", clearErr))
		} else if removed > 0 {
			a.logs.Add(fmt.Sprintf("已清除旧区域登录态 Cookie（%d 项）", removed))
		}
		label := domainLabel(switchTo)
		a.logs.Add(fmt.Sprintf("检测到该 Apple ID 需使用%s，已自动切换服务器区域、清除旧 Cookie 并重启，请重新输入密码验证", label))
		notice := fmt.Sprintf("苹果要求该账号使用%s，已自动为您切换服务器区域并重启，请重新输入 Apple ID 密码验证。", label)
		if startErr := a.startProcessWithNotice(notice); startErr != nil {
			a.mu.Lock()
			a.lastErr = startErr.Error()
			a.mu.Unlock()
			a.logs.Add(fmt.Sprintf("自动切换区域后重启失败: %v", startErr))
		}
		return
	}

	if err != nil && !wasStopping {
		if logErr != "" {
			a.lastErr = logErr
		} else {
			a.lastErr = err.Error()
		}
	}
	a.mu.Unlock()

	if wasStopping {
		a.logs.Add("同步任务已停止")
	} else if err != nil {
		a.logs.Add(fmt.Sprintf("icloudpd 异常退出 (code=%d): %v", code, err))
	} else {
		a.logs.Add("icloudpd 执行完成（单次任务已退出）")
	}
}

func (a *App) stopProcess() {
	a.mu.Lock()
	if !a.running || a.cmd == nil || a.cmd.Process == nil {
		a.mu.Unlock()
		return
	}
	cmd := a.cmd
	a.stopping = true
	a.mu.Unlock()

	_ = cmd.Process.Signal(syscall.SIGTERM)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		stillRunning := a.running && a.cmd == cmd
		a.mu.Unlock()
		if !stillRunning {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
}

func (a *App) fetchUpstreamJSON(path string) map[string]any {
	resp, err := a.httpClient.Get(a.upstreamURL + path)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil
	}
	return out
}

func (a *App) postUpstream(path string, form url.Values) (int, string, error) {
	req, err := http.NewRequest(http.MethodPost, a.upstreamURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, "", err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, strings.TrimSpace(string(body)), nil
}

func (a *App) countCookieFiles() int {
	entries, err := os.ReadDir(a.cookieDir)
	if err != nil {
		return 0
	}
	count := 0
	for _, e := range entries {
		if !e.IsDir() {
			count++
		}
	}
	return count
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"version": a.version,
		})
	})

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})

	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		cfg := a.cfg
		running := a.running
		pid := a.pid
		lastErr := a.lastErr
		lastLogError := a.lastLogError
		exitCode := a.exitCode
		started := a.started
		a.mu.Unlock()

		var upstreamStatus map[string]any
		var upstreamActivity map[string]any
		if running {
			upstreamStatus = a.fetchUpstreamJSON("/api/status")
			upstreamActivity = a.fetchUpstreamJSON("/api/activity?limit=25")
		}

		state := "stopped"
		if running {
			state = "starting"
			if s, ok := upstreamStatus["state"].(string); ok && s != "" {
				state = s
			}
		} else if lastErr != "" {
			state = "error"
		}

		dirInfo, dirErr := os.Stat(cfg.Directory)
		dirExists := dirErr == nil && dirInfo.IsDir()

		var startedAt string
		if running && !started.IsZero() {
			startedAt = started.Format(time.RFC3339)
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"state":            state,
			"running":          running,
			"pid":              pid,
			"started_at":       startedAt,
			"last_error":       lastErr,
			"last_log_error":   lastLogError,
			"exit_code":        exitCode,
			"version":          a.version,
			"cookie_files":     a.countCookieFiles(),
			"home_mount":       a.homeMount,
			"dir_exists":       dirExists,
			"config":           cfg,
			"upstream":         upstreamStatus,
			"recent_activity":  upstreamActivity,
		})
	})

	mux.HandleFunc("POST /api/config", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Config  Config `json:"config"`
			Restart bool   `json:"restart"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效: " + err.Error()})
			return
		}
		validated, err := a.validateConfig(req.Config)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := a.saveConfig(validated); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存配置失败: " + err.Error()})
			return
		}
		a.mu.Lock()
		a.cfg = validated
		a.domainAutoSwitched = false
		a.pendingDomainSwitch = ""
		wasRunning := a.running
		a.mu.Unlock()
		a.logs.Add("配置已保存")

		if req.Restart {
			if wasRunning {
				a.stopProcess()
			}
			if err := a.startProcess(); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "配置已保存，但启动失败: " + err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": validated})
	})

	mux.HandleFunc("POST /api/start", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		a.domainAutoSwitched = false
		a.pendingDomainSwitch = ""
		a.mu.Unlock()
		if err := a.startProcess(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/stop", func(w http.ResponseWriter, _ *http.Request) {
		a.stopProcess()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/resume", func(w http.ResponseWriter, _ *http.Request) {
		code, body, err := a.postUpstream("/resume", nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "连接 icloudpd 内置服务失败: " + err.Error()})
			return
		}
		if code >= 400 {
			writeJSON(w, code, map[string]any{"error": body})
			return
		}
		a.mu.Lock()
		a.lastLogError = ""
		a.mu.Unlock()
		a.logs.Add("已触发立即同步")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/cancel", func(w http.ResponseWriter, _ *http.Request) {
		code, body, err := a.postUpstream("/cancel", nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "连接 icloudpd 内置服务失败: " + err.Error()})
			return
		}
		if code >= 400 {
			writeJSON(w, code, map[string]any{"error": body})
			return
		}
		a.logs.Add("已请求取消当前同步")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/auth/password", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效"})
			return
		}
		if body.Password == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请输入 Apple ID 密码"})
			return
		}
		form := url.Values{"password": {body.Password}}
		code, respText, err := a.postUpstream("/password", form)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "提交密码失败（icloudpd 尚未就绪）: " + err.Error()})
			return
		}
		if code >= 400 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "当前状态不接受密码或提交被拒绝"})
			return
		}
		_ = respText
		a.mu.Lock()
		a.lastLogError = ""
		a.mu.Unlock()
		a.logs.Add("已向 icloudpd 提交 Apple ID 密码（未落盘保存）")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/auth/code", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效"})
			return
		}
		codeVal := strings.TrimSpace(body.Code)
		if codeVal == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请输入双重认证验证码"})
			return
		}
		form := url.Values{"code": {codeVal}}
		code, _, err := a.postUpstream("/code", form)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "提交验证码失败: " + err.Error()})
			return
		}
		if code >= 400 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "验证码无效或当前不在验证状态"})
			return
		}
		a.mu.Lock()
		a.lastLogError = ""
		a.mu.Unlock()
		a.logs.Add("已向 icloudpd 提交 2FA 验证码")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/cookies/clear", func(w http.ResponseWriter, _ *http.Request) {
		a.stopProcess()
		removed, err := a.clearCookieFiles()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		a.mu.Lock()
		a.lastLogError = ""
		a.domainAutoSwitched = false
		a.pendingDomainSwitch = ""
		a.mu.Unlock()
		a.logs.Add(fmt.Sprintf("已清除登录态 Cookie（%d 项）", removed))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed})
	})

	mux.HandleFunc("GET /api/logs", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"lines": a.logs.Snapshot()})
	})

	mux.HandleFunc("POST /api/logs/clear", func(w http.ResponseWriter, _ *http.Request) {
		a.logs.Clear()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/dirs", func(w http.ResponseWriter, r *http.Request) {
		reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
		if reqPath == "" {
			reqPath = a.homeMount
		}
		if !filepath.IsAbs(reqPath) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "目录必须是绝对路径"})
			return
		}
		clean := filepath.Clean(reqPath)
		if !isWithinBase(clean, a.homeMount) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "仅允许浏览网盘目录 " + a.homeMount})
			return
		}
		// Walk up to the nearest existing ancestor inside homeMount so first-time
		// browsing of a not-yet-created default folder does not return 400.
		for clean != a.homeMount {
			if info, err := os.Stat(clean); err == nil && info.IsDir() {
				break
			}
			parentDir := filepath.Dir(clean)
			if !isWithinBase(parentDir, a.homeMount) {
				clean = a.homeMount
				break
			}
			clean = parentDir
		}
		entries, err := os.ReadDir(clean)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "读取目录失败: " + err.Error()})
			return
		}
		dirs := make([]string, 0)
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			dirs = append(dirs, e.Name())
		}
		sort.Strings(dirs)
		parent := ""
		if clean != a.homeMount {
			p := filepath.Dir(clean)
			if isWithinBase(p, a.homeMount) {
				parent = p
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"path":   clean,
			"parent": parent,
			"root":   a.homeMount,
			"dirs":   dirs,
		})
	})

	return mux
}

func main() {
	app := newApp()
	addr := envOr("LISTEN_ADDR", "0.0.0.0:8086")

	app.mu.Lock()
	shouldAutoStart := app.cfg.AutoStart && app.cfg.Username != ""
	app.mu.Unlock()
	if shouldAutoStart {
		if err := app.startProcess(); err != nil {
			app.logs.Add("自动启动失败: " + err.Error())
		}
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           app.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		app.stopProcess()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	fmt.Printf("[icloudpd-webui] listening on %s (version=%s, data=%s, home=%s)\n", addr, app.version, app.dataDir, app.homeMount)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "[icloudpd-webui] server error: %v\n", err)
		os.Exit(1)
	}
}

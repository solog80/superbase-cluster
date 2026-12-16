package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Server-side media fetcher. Reporters/editors can paste a public link
// (direct, Dropbox, Google Drive, WeTransfer best-effort) into a draft story;
// a durable job downloads it, stores it on QNAP and registers a ready
// story_media row. Public links only, size-capped, and every redirect/dial is
// checked so a link cannot reach private/mesh addresses (SSRF guard).

const (
	storyFetcherUA        = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36 SaltMediaStoryFetcher/1.0"
	storyDownloadMaxTries = 3
)

type storyDownloadJob struct {
	ID         string `json:"id"`
	StoryID    string `json:"story_id"`
	ReporterID string `json:"reporter_id"`
	SourceURL  string `json:"source_url"`
	Provider   string `json:"provider"`
	Status     string `json:"status"`
	Attempts   int    `json:"attempts"`
	Error      string `json:"error"`
	MediaID    string `json:"media_id"`
}

func isPublicStoryIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	if ip.Equal(net.ParseIP("169.254.169.254")) {
		return false
	}
	return true
}

func validatePublicStoryURL(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("invalid link")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("only http/https links are supported")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("link is missing a host")
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".local") {
		return fmt.Errorf("link host is not public")
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("could not resolve link host")
	}
	for _, ip := range ips {
		if isPublicStoryIP(ip) {
			return nil
		}
	}
	return fmt.Errorf("link host is not public")
}

func safeStoryDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ip := range ips {
		if !isPublicStoryIP(ip) {
			continue
		}
		d := net.Dialer{Timeout: 30 * time.Second}
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no public address for %s", host)
}

func newStoryFetcherClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	tr := &http.Transport{
		DialContext:           safeStoryDialContext,
		TLSHandshakeTimeout:   20 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: tr,
		Jar:       jar,
		Timeout:   30 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return fmt.Errorf("too many redirects")
			}
			return validatePublicStoryURL(req.URL)
		},
	}
}

func storyFetchRequest(ctx context.Context, method, rawURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", storyFetcherUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json,video/*,audio/*,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	return req, nil
}

func detectStoryProvider(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "direct"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "dropbox.com" || strings.HasSuffix(host, ".dropbox.com"):
		return "dropbox"
	case host == "drive.google.com" || strings.HasSuffix(host, ".drive.google.com") || host == "docs.google.com":
		return "google_drive"
	case host == "we.tl" || host == "wetransfer.com" || strings.HasSuffix(host, ".wetransfer.com"):
		return "wetransfer"
	case host == "transfernow.net" || strings.HasSuffix(host, ".transfernow.net"):
		return "transfernow"
	case host == "fromsmash.com" || strings.HasSuffix(host, ".fromsmash.com") || host == "fromsmash.co" || strings.HasSuffix(host, ".fromsmash.co"):
		return "fromsmash"
	default:
		return "direct"
	}
}

func googleDriveFileID(u *url.URL) string {
	if id := strings.TrimSpace(u.Query().Get("id")); id != "" {
		return id
	}
	re := regexp.MustCompile(`(?i)/file/d/([a-zA-Z0-9_-]+)`)
	if m := re.FindStringSubmatch(u.Path); len(m) > 1 {
		return m[1]
	}
	re = regexp.MustCompile(`(?i)/([a-zA-Z0-9_-]{20,})`)
	if m := re.FindStringSubmatch(u.Path); len(m) > 1 {
		return m[1]
	}
	return ""
}

func (s *server) resolveStoryMediaURL(ctx context.Context, rawURL string) (string, string, error) {
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", fmt.Errorf("invalid link")
	}
	if u.User != nil {
		return "", "", fmt.Errorf("links with embedded credentials are not supported")
	}
	if err := validatePublicStoryURL(u); err != nil {
		return "", "", err
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "dropbox.com" || strings.HasSuffix(host, ".dropbox.com"):
		q := u.Query()
		q.Set("dl", "1")
		u.RawQuery = q.Encode()
		return u.String(), "dropbox", nil
	case host == "drive.google.com" || strings.HasSuffix(host, ".drive.google.com") || host == "docs.google.com":
		id := googleDriveFileID(u)
		if id == "" {
			return "", "google_drive", fmt.Errorf("could not find the Google Drive file id in this link")
		}
		return "https://drive.google.com/uc?export=download&id=" + url.QueryEscape(id), "google_drive", nil
	case host == "we.tl" || host == "wetransfer.com" || strings.HasSuffix(host, ".wetransfer.com"):
		link, err := s.resolveWeTransfer(ctx, u.String())
		if err != nil {
			return "", "wetransfer", err
		}
		return link, "wetransfer", nil
	case host == "transfernow.net" || strings.HasSuffix(host, ".transfernow.net"):
		link, err := s.resolveTransferNow(ctx, u)
		if err != nil {
			return "", "transfernow", err
		}
		return link, "transfernow", nil
	case host == "fromsmash.com" || strings.HasSuffix(host, ".fromsmash.com"):
		link, err := s.resolveFromSmash(ctx, u)
		if err != nil {
			return "", "fromsmash", err
		}
		return link, "fromsmash", nil
	default:
		return u.String(), "direct", nil
	}
}

// resolveTransferNow uses the public downloader API that the TransferNow web
// page calls. The share URL carries the transfer id and user secret either as
// /dl/<id>/<secret> or as utm_source/utm_medium query params.
func (s *server) resolveTransferNow(ctx context.Context, u *url.URL) (string, error) {
	transferID, secret, fileID := transferNowIDs(u)
	if transferID == "" {
		return "", fmt.Errorf("could not find the TransferNow transfer id in this link")
	}
	q := url.Values{
		"transferId": {transferID},
		"preview":    {"false"},
	}
	if secret != "" {
		q.Set("userSecret", secret)
	}
	if fileID != "" {
		q.Set("fileId", fileID)
	}
	api := "https://www.transfernow.net/api/transfer/downloads/link?" + q.Encode()
	client := newStoryFetcherClient()
	req, err := storyFetchRequest(ctx, http.MethodGet, api)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("TransferNow did not return a download link (%d); check that the transfer is still available", resp.StatusCode)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &out); err != nil || strings.TrimSpace(out.URL) == "" {
		return "", fmt.Errorf("TransferNow did not return a download link; the link may require a password or email")
	}
	link := strings.TrimSpace(out.URL)
	parsed, err := url.Parse(link)
	if err != nil {
		return "", fmt.Errorf("TransferNow returned an invalid download link")
	}
	if !parsed.IsAbs() {
		base, _ := url.Parse("https://www.transfernow.net")
		parsed = base.ResolveReference(parsed)
		link = parsed.String()
	}
	if err := validatePublicStoryURL(parsed); err != nil {
		return "", err
	}
	return link, nil
}

func transferNowIDs(u *url.URL) (transferID, secret, fileID string) {
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "dl" {
			if i+1 < len(parts) {
				transferID = parts[i+1]
			}
			if i+2 < len(parts) {
				secret = parts[i+2]
			}
			break
		}
	}
	q := u.Query()
	if transferID == "" {
		transferID = strings.TrimSpace(q.Get("utm_source"))
	}
	if secret == "" {
		secret = strings.TrimSpace(q.Get("utm_medium"))
	}
	if fileID == "" {
		fileID = strings.TrimSpace(q.Get("utm_term"))
	}
	if fileID == "" {
		fileID = strings.TrimSpace(q.Get("fileId"))
	}
	if fileID == "" {
		fileID = strings.TrimSpace(q.Get("previewFile"))
	}
	return transferID, secret, fileID
}

func (s *server) resolveFromSmash(ctx context.Context, u *url.URL) (string, error) {
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	transferID := ""
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			transferID = p
			break
		}
	}
	if transferID == "" {
		return "", fmt.Errorf("could not read Smash transfer id from this link")
	}

	client := newStoryFetcherClient()
	accReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://iam.eu-west-3.fromsmash.co/account", strings.NewReader("{}"))
	if err != nil {
		return "", err
	}
	accReq.Header.Set("User-Agent", storyFetcherUA)
	accReq.Header.Set("Content-Type", "application/json")
	accReq.Header.Set("Accept", "application/json")
	accResp, err := client.Do(accReq)
	if err != nil {
		return "", fmt.Errorf("could not contact Smash: %w", err)
	}
	accBody, _ := io.ReadAll(io.LimitReader(accResp.Body, 1<<20))
	accResp.Body.Close()
	if accResp.StatusCode >= 300 {
		return "", fmt.Errorf("Smash guest session failed (%d)", accResp.StatusCode)
	}
	var acc struct {
		Account struct {
			Token struct {
				Token string `json:"token"`
			} `json:"token"`
		} `json:"account"`
	}
	if err := json.Unmarshal(accBody, &acc); err != nil || strings.TrimSpace(acc.Account.Token.Token) == "" {
		return "", fmt.Errorf("Smash did not return a guest token")
	}
	token := strings.TrimSpace(acc.Account.Token.Token)

	regions := []string{"eu-central-1", "eu-west-3", "eu-west-1", "eu-west-2", "us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1"}
	type smashFile struct {
		Download string `json:"download"`
		Name     string `json:"name"`
		Ext      string `json:"ext"`
		Size     int64  `json:"size"`
	}
	for _, region := range regions {
		endpoint := fmt.Sprintf("https://transfer.%s.fromsmash.co/transfer/%s/files/preview?version=07-2020", region, url.PathEscape(transferID))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", storyFetcherUA)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			continue
		}
		if resp.StatusCode >= 300 {
			return "", fmt.Errorf("Smash transfer could not be read (%d); it may be expired or password-protected", resp.StatusCode)
		}
		var out struct {
			Files []smashFile `json:"files"`
		}
		if err := json.Unmarshal(body, &out); err != nil || len(out.Files) == 0 {
			return "", fmt.Errorf("Smash transfer has no downloadable files")
		}
		pick := ""
		// Prefer video, then audio, then image, then first downloadable file.
		for _, want := range []string{"video", "audio", "image", ""} {
			for _, f := range out.Files {
				dl := strings.TrimSpace(f.Download)
				if dl == "" {
					continue
				}
				if want == "" {
					pick = dl
					break
				}
				ext := strings.ToLower(strings.TrimSpace(f.Ext))
				if ext == "" {
					ext = strings.ToLower(filepath.Ext(f.Name))
				}
				if ext != "" && !strings.HasPrefix(ext, ".") {
					ext = "." + ext
				}
				mt := storyMimeForFilename("file" + ext)
				if mt == "" {
					mt = cleanContentType(mime.TypeByExtension(ext))
				}
				if kind, ok := storyKindForMime(mt); ok && kind == want {
					pick = dl
					break
				}
			}
			if pick != "" {
				break
			}
		}
		if pick == "" {
			return "", fmt.Errorf("Smash transfer did not include a direct download URL")
		}
		parsed, err := url.Parse(pick)
		if err != nil {
			return "", fmt.Errorf("Smash returned an invalid download URL")
		}
		if err := validatePublicStoryURL(parsed); err != nil {
			return "", err
		}
		return pick, nil
	}
	return "", fmt.Errorf("Smash transfer was not found; it may have expired")
}

func (s *server) resolveWeTransfer(ctx context.Context, rawURL string) (string, error) {
	client := newStoryFetcherClient()
	req, err := storyFetchRequest(ctx, http.MethodGet, rawURL)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	text := string(body)
	if link := findWeTransferDirectLink(text); link != "" {
		return link, nil
	}

	nextRE := regexp.MustCompile(`(?is)<script[^>]+id="__NEXT_DATA__"[^>]*>(.*?)</script>`)
	if m := nextRE.FindStringSubmatch(text); len(m) > 1 {
		var data any
		if json.Unmarshal([]byte(m[1]), &data) == nil {
			var candidates []string
			walkStoryJSON(data, func(v string) {
				low := strings.ToLower(v)
				if strings.Contains(low, "wetransfer.com") && (strings.Contains(low, "download") || strings.Contains(low, "direct")) {
					candidates = append(candidates, v)
				}
			})
			for _, c := range candidates {
				if link := normalizeWeTransferLink(c); link != "" {
					return link, nil
				}
			}
		}
	}

	// Best-effort public API attempt (undocumented, can change). The page load
	// above usually leaves the CSRF cookie needed for this.
	if id, hash := weTransferIDs(resp.Request.URL); id != "" && hash != "" {
		csrf := weTransferCSRF(client, resp.Request.URL, text)
		payload, _ := json.Marshal(map[string]any{
			"security_hash": hash,
			"intent":        "entire_transfer",
		})
		api := "https://wetransfer.com/api/v4/transfers/" + url.PathEscape(id) + "/download"
		req2, err := http.NewRequestWithContext(ctx, http.MethodPost, api, strings.NewReader(string(payload)))
		if err == nil {
			req2.Header.Set("User-Agent", storyFetcherUA)
			req2.Header.Set("Content-Type", "application/json")
			req2.Header.Set("Accept", "application/json")
			req2.Header.Set("x-requested-with", "XMLHttpRequest")
			if csrf != "" {
				req2.Header.Set("x-csrf-token", csrf)
			}
			if resp2, err := client.Do(req2); err == nil {
				b, _ := io.ReadAll(io.LimitReader(resp2.Body, 4<<20))
				resp2.Body.Close()
				if link := findWeTransferDirectLink(string(b)); link != "" {
					return link, nil
				}
			}
		}
	}

	return "", fmt.Errorf("WeTransfer link could not be resolved automatically; download it and upload the file manually")
}

func walkStoryJSON(v any, fn func(string)) {
	switch t := v.(type) {
	case string:
		fn(t)
	case []any:
		for _, item := range t {
			walkStoryJSON(item, fn)
		}
	case map[string]any:
		for _, item := range t {
			walkStoryJSON(item, fn)
		}
	}
}

func weTransferIDs(u *url.URL) (string, string) {
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "downloads" && i+2 < len(parts) {
			return parts[i+1], parts[i+2]
		}
	}
	return "", ""
}

func weTransferCSRF(client *http.Client, u *url.URL, body string) string {
	if client.Jar != nil {
		for _, c := range client.Jar.Cookies(u) {
			if strings.EqualFold(c.Name, "csrf-token") || strings.EqualFold(c.Name, "csrf_token") {
				return c.Value
			}
		}
	}
	re := regexp.MustCompile(`(?is)<meta[^>]+name="csrf-token"[^>]+content="([^"]+)"`)
	if m := re.FindStringSubmatch(body); len(m) > 1 {
		return html.UnescapeString(m[1])
	}
	return ""
}

func decodeJSONSlashes(s string) string {
	s = strings.ReplaceAll(s, `\/`, "/")
	s = strings.ReplaceAll(s, `\u0026`, "&")
	s = strings.ReplaceAll(s, `\u003d`, "=")
	s = strings.ReplaceAll(s, `\u003D`, "=")
	s = strings.ReplaceAll(s, `\u002F`, "/")
	return html.UnescapeString(s)
}

func normalizeWeTransferLink(raw string) string {
	raw = strings.TrimSpace(decodeJSONSlashes(raw))
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	lowHost := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(lowHost, "wetransfer.com") {
		return ""
	}
	lowPath := strings.ToLower(u.Path)
	if strings.HasPrefix(lowPath, "/downloads/") || strings.Contains(lowPath, "/api/") {
		return ""
	}
	if err := validatePublicStoryURL(u); err != nil {
		return ""
	}
	return u.String()
}

func findWeTransferDirectLink(text string) string {
	text = decodeJSONSlashes(text)
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`https?://download\.wetransfer\.com[^\s"'<>\\]+`),
		regexp.MustCompile(`https?://[^\s"'<>\\]*wetransfer\.com/[^\s"'<>\\]*(?:download|direct)[^\s"'<>\\]*`),
	}
	for _, re := range patterns {
		for _, m := range re.FindAllString(text, -1) {
			if link := normalizeWeTransferLink(m); link != "" {
				return link
			}
		}
	}
	return ""
}

func storyMimeForFilename(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4":
		return "video/mp4"
	case ".m4v":
		return "video/x-m4v"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".m4a":
		return "audio/x-m4a"
	case ".aac":
		return "audio/aac"
	case ".ogg", ".oga":
		return "audio/ogg"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	}
	return ""
}

func storyMediaExtAllowed(name string) bool {
	return storyMimeForFilename(name) != ""
}

func cleanContentType(ct string) string {
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func storyDownloadFilename(resp *http.Response, mimeType string) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if name := strings.TrimSpace(params["filename"]); name != "" {
				return sanitizeStoryFilename(name)
			}
		}
	}
	base := path.Base(resp.Request.URL.Path)
	if unescaped, err := url.PathUnescape(base); err == nil {
		base = unescaped
	}
	if base == "" || base == "." || base == "/" || base == "uc" || base == "download" {
		base = "media"
	}
	base = sanitizeStoryFilename(base)
	if filepath.Ext(base) == "" && mimeType != "" {
		if ext := storyExtForMime(mimeType); ext != "" {
			base += ext
		} else if exts, _ := mime.ExtensionsByType(mimeType); len(exts) > 0 {
			base += exts[0]
		}
	}
	return base
}

func storyExtForMime(m string) string {
	switch cleanContentType(m) {
	case "video/mp4":
		return ".mp4"
	case "video/x-m4v":
		return ".m4v"
	case "video/quicktime":
		return ".mov"
	case "video/webm":
		return ".webm"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/mp4", "audio/x-m4a", "audio/m4a":
		return ".m4a"
	case "audio/aac":
		return ".aac"
	case "audio/ogg":
		return ".ogg"
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	}
	return ""
}

type storyProgressWriter struct {
	w     io.Writer
	n     int64
	total int64
	last  time.Time
	cb    func(int64, int64)
}

func (p *storyProgressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.n += int64(n)
	if p.cb != nil && time.Since(p.last) >= 1500*time.Millisecond {
		p.last = time.Now()
		p.cb(p.n, p.total)
	}
	return n, err
}

func writeLimitedFile(r io.Reader, dst string, max, total int64, onProgress func(int64, int64)) (int64, error) {
	f, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if total < 0 {
		total = 0
	}
	pw := &storyProgressWriter{w: f, total: total, cb: onProgress}
	n, err := io.Copy(pw, io.LimitReader(r, max+1))
	if err != nil {
		_ = os.Remove(dst)
		return n, err
	}
	if n > max {
		_ = os.Remove(dst)
		return n, fmt.Errorf("file is larger than the %d MB limit", max/(1<<20))
	}
	if n == 0 {
		_ = os.Remove(dst)
		return 0, fmt.Errorf("downloaded file is empty")
	}
	if onProgress != nil {
		onProgress(n, total)
	}
	return n, nil
}

type storyProgressReporter struct {
	ctx     context.Context
	s       *server
	jobID   string
	last    time.Time
	lastPct int
}

func (p *storyProgressReporter) update(downloaded, total int64) {
	if p == nil || p.s == nil || p.jobID == "" {
		return
	}
	force := total > 0 && downloaded >= total
	if !force && time.Since(p.last) < 1200*time.Millisecond {
		return
	}
	p.last = time.Now()
	if total < 0 {
		total = 0
	}
	pct := 0
	if total > 0 {
		pct = int(downloaded * 100 / total)
		if pct >= 100 {
			// 100 is reserved for the ready state after the QNAP write completes.
			pct = 99
		}
		if pct < 0 {
			pct = 0
		}
	}
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	_ = p.s.restPatch(ctx, "story_download_jobs", "id=eq."+url.QueryEscape(p.jobID), map[string]any{
		"progress":         pct,
		"bytes_downloaded": downloaded,
		"bytes_total":      total,
	})
	p.lastPct = pct
}

func googleDriveConfirmURL(body []byte, current string) string {
	text := string(body)
	id := ""
	if u, err := url.Parse(current); err == nil {
		id = u.Query().Get("id")
	}
	formRE := regexp.MustCompile(`(?is)<form\b[^>]*>.*?</form>`)
	actionRE := regexp.MustCompile(`(?i)action="([^"]+)"`)
	inputRE := regexp.MustCompile(`(?is)<input\b[^>]*>`)
	nameRE := regexp.MustCompile(`(?i)name="([^"]+)"`)
	valueRE := regexp.MustCompile(`(?i)value="([^"]+)"`)
	for _, form := range formRE.FindAllString(text, -1) {
		am := actionRE.FindStringSubmatch(form)
		if len(am) < 2 {
			continue
		}
		action := html.UnescapeString(am[1])
		if !strings.Contains(strings.ToLower(action), "drive") && !strings.Contains(strings.ToLower(action), "download") {
			continue
		}
		q := url.Values{}
		for _, tag := range inputRE.FindAllString(form, -1) {
			nm := nameRE.FindStringSubmatch(tag)
			if len(nm) < 2 {
				continue
			}
			vm := valueRE.FindStringSubmatch(tag)
			val := ""
			if len(vm) > 1 {
				val = html.UnescapeString(vm[1])
			}
			q.Set(html.UnescapeString(nm[1]), val)
		}
		if q.Get("id") == "" && id != "" {
			q.Set("id", id)
		}
		if q.Get("export") == "" {
			q.Set("export", "download")
		}
		if strings.HasPrefix(action, "/") {
			action = "https://drive.google.com" + action
		}
		sep := "?"
		if strings.Contains(action, "?") {
			sep = "&"
		}
		return action + sep + q.Encode()
	}

	confirmRE := regexp.MustCompile(`(?i)confirm=([0-9A-Za-z_-]+)`)
	cm := confirmRE.FindStringSubmatch(text)
	if len(cm) > 1 && id != "" {
		u, _ := url.Parse("https://drive.usercontent.google.com/download")
		q := u.Query()
		q.Set("id", id)
		q.Set("export", "download")
		q.Set("confirm", cm[1])
		uuidRE := regexp.MustCompile(`(?i)uuid=([0-9A-Za-z_-]+)`)
		if um := uuidRE.FindStringSubmatch(text); len(um) > 1 {
			q.Set("uuid", um[1])
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	return ""
}

func extractStoryZip(zipPath, tmpDir string, max int64) (string, string, string, int64, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", "", "", 0, fmt.Errorf("could not read downloaded archive")
	}
	defer zr.Close()
	var best *zip.File
	var bestSize uint64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.UncompressedSize64 == 0 || f.UncompressedSize64 > uint64(max) {
			continue
		}
		if !storyMediaExtAllowed(f.Name) {
			continue
		}
		if f.UncompressedSize64 > bestSize {
			best = f
			bestSize = f.UncompressedSize64
		}
	}
	if best == nil {
		return "", "", "", 0, fmt.Errorf("archive does not contain an allowed video or audio file")
	}
	rc, err := best.Open()
	if err != nil {
		return "", "", "", 0, err
	}
	defer rc.Close()
	name := sanitizeStoryFilename(path.Base(best.Name))
	outPath := filepath.Join(tmpDir, "archive-"+name)
	n, err := writeLimitedFile(rc, outPath, max, 0, nil)
	if err != nil {
		return "", "", "", 0, err
	}
	mimeType := storyMimeForFilename(name)
	if mimeType == "" {
		mimeType = storyMimeForFilename(best.Name)
	}
	if mimeType == "" {
		mimeType = cleanContentType(mime.TypeByExtension(strings.ToLower(filepath.Ext(name))))
	}
	return outPath, name, mimeType, n, nil
}

func (s *server) downloadStoryFile(ctx context.Context, directURL, provider, tmpDir string, onProgress func(int64, int64)) (string, string, string, int64, error) {
	client := newStoryFetcherClient()
	max := storyMaxBytes()

	for attempt := 0; attempt < 2; attempt++ {
		req, err := storyFetchRequest(ctx, http.MethodGet, directURL)
		if err != nil {
			return "", "", "", 0, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", "", "", 0, err
		}

		ct := cleanContentType(resp.Header.Get("Content-Type"))
		if provider == "google_drive" && attempt == 0 && strings.Contains(ct, "text/html") {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
			next := googleDriveConfirmURL(body, directURL)
			if next == "" {
				return "", "", "", 0, fmt.Errorf("Google Drive did not return a downloadable file (is the link public?)")
			}
			directURL = next
			continue
		}

		if resp.StatusCode >= 400 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			resp.Body.Close()
			return "", "", "", 0, fmt.Errorf("download failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}

		if strings.Contains(ct, "zip") || strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".zip") {
			zipPath := filepath.Join(tmpDir, "download.zip")
			if _, err := writeLimitedFile(resp.Body, zipPath, max, resp.ContentLength, onProgress); err != nil {
				resp.Body.Close()
				return "", "", "", 0, err
			}
			resp.Body.Close()
			return extractStoryZip(zipPath, tmpDir, max)
		}

		filename := storyDownloadFilename(resp, ct)
		if resp.ContentLength > max {
			resp.Body.Close()
			return "", "", "", 0, fmt.Errorf("file is larger than the %d MB limit", max/(1<<20))
		}
		outPath := filepath.Join(tmpDir, filename)
		n, err := writeLimitedFile(resp.Body, outPath, max, resp.ContentLength, onProgress)
		resp.Body.Close()
		if err != nil {
			return "", "", "", 0, err
		}
		mimeType := ct
		if mimeType == "" || mimeType == "application/octet-stream" || mimeType == "binary/octet-stream" {
			mimeType = storyMimeForFilename(filename)
		}
		if mimeType == "" {
			mimeType = cleanContentType(mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))))
		}
		return outPath, filename, mimeType, n, nil
	}
	return "", "", "", 0, fmt.Errorf("could not resolve a downloadable file from this link")
}

func (s *server) runStoryDownload(ctx context.Context, job storyDownloadJob) error {
	providerLabel := storyProviderLabel(job.Provider)
	if providerLabel == "" {
		providerLabel = "media"
	}
	prog := s.ensureWhatsAppProgressForStory(ctx, "dl:"+job.ID, job.ReporterID, job.StoryID,
		fmt.Sprintf("⏳ Starting %s download...", providerLabel), "story-dl-start:"+job.ID)
	prog.update(ctx, fmt.Sprintf("⏳ Resolving %s link...", providerLabel), true)

	directURL, provider, err := s.resolveStoryMediaURL(ctx, job.SourceURL)
	if err != nil {
		return err
	}
	if lbl := storyProviderLabel(provider); lbl != "" {
		providerLabel = lbl
	}
	tmpDir := filepath.Join(storyUploadRoot(), "downloads", job.ID)
	if err := os.MkdirAll(tmpDir, 0750); err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	reporter := &storyProgressReporter{ctx: ctx, s: s, jobID: job.ID}
	prog.update(ctx, fmt.Sprintf("⏳ Downloading from %s...", providerLabel), true)
	mediaPath, filename, mimeType, size, err := s.downloadStoryFile(ctx, directURL, provider, tmpDir, func(downloaded, total int64) {
		reporter.update(downloaded, total)
		prog.update(ctx, formatWhatsAppTransferStatus("Downloading from "+providerLabel, downloaded, total), false)
	})
	if err != nil {
		return err
	}
	kind, ok := storyKindForMime(mimeType)
	if !ok {
		return fmt.Errorf("downloaded file type %q is not supported (use mp4/mov/webm or mp3/wav/m4a/aac)", mimeType)
	}
	safeName := sanitizeStoryFilename(filename)
	prog.update(ctx, fmt.Sprintf("⏳ Saving %s (%s) to newsroom storage...", safeName, formatWhatsAppBytes(size)), true)
	key := "stories/" + job.ReporterID + "/" + job.StoryID + "/" + job.ID + "/" + safeName
	storageProvider, err := s.storeStoryObjectWithProgress(ctx, key, mimeType, []string{mediaPath}, size, func(uploaded, total int64) {
		prog.update(ctx, formatWhatsAppTransferStatus("Saving "+safeName+" to storage", uploaded, total), false)
	})
	if err != nil {
		return err
	}

	media := map[string]any{
		"id":                newUUID(),
		"story_id":          job.StoryID,
		"kind":              kind,
		"provider":          storageProvider,
		"storage_key":       key,
		"mime_type":         mimeType,
		"size_bytes":        size,
		"duration_s":        0,
		"status":            "ready",
		"source_url":        job.SourceURL,
		"source_provider":   provider,
		"original_filename": safeName,
	}
	if err := s.restPostRow(ctx, "story_media", media); err != nil {
		return err
	}
	if err := s.restPatch(ctx, "story_download_jobs", "id=eq."+url.QueryEscape(job.ID), map[string]any{
		"status":           "ready",
		"media_id":         media["id"],
		"error":            nil,
		"progress":         100,
		"bytes_downloaded": size,
		"bytes_total":      size,
		"finished_at":      time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	log.Printf("[story-download] ready job=%s story=%s media=%s type=%s bytes=%d via=%s source=%s", job.ID, job.StoryID, media["id"], mimeType, size, provider, job.SourceURL)
	doneMsg := fmt.Sprintf("✅ %s attached: %s (%s).\n\nSend more files/links, or reply DONE to review and submit.",
		whatsAppMediaKindLabel(kind), safeName, formatWhatsAppBytes(size))
	if prog != nil {
		prog.finish(ctx, doneMsg, "story-link-ready:"+job.ID, map[string]any{"step": "media", "story_id": job.StoryID, "job_id": job.ID})
		s.clearWhatsAppProgress("dl:" + job.ID)
	} else {
		s.notifyWhatsAppStoryLinkStatus(ctx, job.ReporterID, job.StoryID, job.ID, kind, "")
	}
	return nil
}

func (s *server) processOneStoryDownload(ctx context.Context) bool {
	body, _, err := s.doRest(ctx, "story_download_jobs", url.Values{
		"select": {"*"},
		"status": {"eq.queued"},
		"order":  {"created_at.asc"},
		"limit":  {"1"},
	})
	if err != nil {
		log.Printf("[story-download] queue read failed: %v", err)
		return false
	}
	var rows []storyDownloadJob
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) == 0 {
		return false
	}
	job := rows[0]
	attempts := job.Attempts + 1
	claimed, err := s.restPatchCount(ctx, "story_download_jobs", "id=eq."+url.QueryEscape(job.ID)+",status=eq.queued", map[string]any{
		"status":           "downloading",
		"attempts":         attempts,
		"started_at":       time.Now().UTC().Format(time.RFC3339),
		"error":            nil,
		"progress":         0,
		"bytes_downloaded": 0,
		"bytes_total":      0,
	})
	if err != nil || claimed == 0 {
		return true
	}
	job.Attempts = attempts

	jobCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	err = s.runStoryDownload(jobCtx, job)
	cancel()

	if err != nil {
		msg := err.Error()
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		upd := map[string]any{"error": msg}
		if attempts < storyDownloadMaxTries {
			upd["status"] = "queued"
		} else {
			upd["status"] = "failed"
			upd["finished_at"] = time.Now().UTC().Format(time.RFC3339)
		}
		_ = s.restPatch(ctx, "story_download_jobs", "id=eq."+url.QueryEscape(job.ID), upd)
		log.Printf("[story-download] job=%s attempt=%d failed: %v", job.ID, attempts, err)
		if attempts < storyDownloadMaxTries {
			if prog := s.getWhatsAppProgress("dl:" + job.ID); prog != nil {
				prog.update(ctx, fmt.Sprintf("⏳ Download interrupted — retrying (attempt %d/%d)...", attempts+1, storyDownloadMaxTries), true)
			}
		} else {
			if prog := s.getWhatsAppProgress("dl:" + job.ID); prog != nil {
				failText := fmt.Sprintf("❌ Could not download your media link (%s).\n\nCheck that the link is public and try another link, send the file directly, or reply SAVE to finish in the app.", truncateWhatsAppText(msg, 220))
				prog.finish(ctx, failText, "story-link-failed:"+job.ID, map[string]any{"step": "media", "story_id": job.StoryID, "job_id": job.ID})
				s.clearWhatsAppProgress("dl:" + job.ID)
			} else {
				s.notifyWhatsAppStoryLinkStatus(ctx, job.ReporterID, job.StoryID, job.ID, "", msg)
			}
		}
	}
	return true
}

func (s *server) startStoryDownloader(ctx context.Context) {
	// Requeue jobs left in-flight by a restart.
	_ = s.restPatch(ctx, "story_download_jobs", "status=eq.downloading", map[string]any{"status": "queued"})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if !s.processOneStoryDownload(ctx) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(8 * time.Second):
				}
			}
		}
	}()
	log.Printf("[story-download] worker started")
}

func (s *server) queueStoryDownloadLink(ctx context.Context, actorID, storyID, rawURL string) (map[string]any, bool, int, error) {
	sourceURL := strings.TrimSpace(rawURL)
	if sourceURL == "" {
		return nil, false, http.StatusBadRequest, fmt.Errorf("url is required")
	}
	if len(sourceURL) > 4000 {
		return nil, false, http.StatusBadRequest, fmt.Errorf("url is too long")
	}
	u, err := url.Parse(sourceURL)
	if err != nil || u.User != nil {
		return nil, false, http.StatusBadRequest, fmt.Errorf("invalid link")
	}
	if err := validatePublicStoryURL(u); err != nil {
		return nil, false, http.StatusBadRequest, err
	}

	story, err := s.storyByID(ctx, storyID)
	if err != nil {
		return nil, false, http.StatusNotFound, err
	}
	if toStr(story["reporter_id"]) != actorID {
		return nil, false, http.StatusForbidden, fmt.Errorf("not your story")
	}
	status := toStr(story["status"])
	if !isEditableStoryStatus(status) && !storyHasUnsubmittedFilings(story) {
		return nil, false, http.StatusConflict, fmt.Errorf("media links can only be fetched while a platform is still awaiting submission")
	}

	if body, _, err := s.doRest(ctx, "story_download_jobs", url.Values{
		"select":     {"*"},
		"story_id":   {"eq." + storyID},
		"source_url": {"eq." + sourceURL},
		"status":     {"in.(queued,downloading)"},
		"limit":      {"1"},
	}); err == nil {
		var existing []map[string]any
		if json.Unmarshal(body, &existing) == nil && len(existing) > 0 {
			return existing[0], true, http.StatusOK, nil
		}
	}

	job := map[string]any{
		"id":          newUUID(),
		"story_id":    storyID,
		"reporter_id": actorID,
		"source_url":  sourceURL,
		"provider":    detectStoryProvider(sourceURL),
		"status":      "queued",
		"attempts":    0,
	}
	if err := s.restPostRow(ctx, "story_download_jobs", job); err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	log.Printf("[story-download] queued job=%s story=%s provider=%s source=%s", job["id"], storyID, job["provider"], sourceURL)
	return job, false, http.StatusAccepted, nil
}

func (s *server) notifyWhatsAppStoryLinkStatus(ctx context.Context, reporterID, storyID, jobID, kind, errMsg string) {
	if s.wa == nil || reporterID == "" || storyID == "" {
		return
	}
	session := s.getWhatsAppStorySession(ctx, reporterID)
	if session == nil || toStr(session["story_id"]) != storyID {
		return
	}
	phone := toStr(session["phone"])
	if phone == "" {
		return
	}
	if errMsg != "" {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			fmt.Sprintf("Could not download your media link (%s).\n\nCheck that the link is public and try another link, send the file directly, or reply SAVE to finish in the app.", truncateWhatsAppText(errMsg, 220)),
			"story-link-failed:"+jobID, map[string]any{"step": "media", "story_id": storyID, "job_id": jobID})
		return
	}
	label := "Media"
	switch kind {
	case "video":
		label = "Video"
	case "audio":
		label = "Audio"
	case "image":
		label = "Image"
	}
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
		fmt.Sprintf("%s link downloaded and attached! Send more files/links, or reply DONE to review and submit.", label),
		"story-link-ready:"+jobID, map[string]any{"step": "media", "story_id": storyID, "job_id": jobID})
}

func (s *server) handleCreateStoryDownload(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) || actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	storyID := strings.TrimSpace(r.URL.Query().Get("id"))
	if storyID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	job, _, code, err := s.queueStoryDownloadLink(ctx, actorID, storyID, in.URL)
	if err != nil {
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, code, map[string]any{"job": job})
}

func (s *server) handleListStoryDownloads(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) || actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "story_download_jobs", url.Values{
		"select":      {"id,story_id,reporter_id,provider,status,progress,bytes_downloaded,bytes_total,error,created_at,stories(title)"},
		"reporter_id": {"eq." + actorID},
		"status":      {"in.(queued,downloading)"},
		"order":       {"created_at.desc"},
		"limit":       {"20"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "invalid response"})
		return
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": rows})
}

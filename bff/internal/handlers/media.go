package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"salt-bff/internal/auth"
)

const whepPublicPrefix = "/api/v1/bff/whep"

var (
	whepLinkNormRe = regexp.MustCompile(`,\s*(<)`)
	portSuffixRe   = regexp.MustCompile(`:\d+$`)
)

func setWhepCORS(h http.Header) {
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "OPTIONS, GET, POST, PATCH, DELETE")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match, Accept")
	h.Set("Access-Control-Expose-Headers", "Link, Location, ETag, Accept-Post")
	h.Set("Cache-Control", "no-store")
}

func normalizeWhepLink(values []string) string {
	joined := strings.Join(values, ", ")
	return whepLinkNormRe.ReplaceAllString(joined, ", $1")
}

func remapWhepLocation(loc, origin string) string {
	if strings.HasPrefix(loc, "/") {
		return whepPublicPrefix + loc
	}
	if origin != "" && strings.HasPrefix(loc, origin) {
		return whepPublicPrefix + strings.TrimPrefix(loc, origin)
	}
	return loc
}

// handleWhep streams WHEP/WebRTC signaling directly to MediaMTX using Go's
// ReverseProxy while preserving CORS, ICE Link spacing, and Location remapping.
func (s *Server) handleWhep(w http.ResponseWriter, r *http.Request) {
	path := r.PathValue("path")
	if path == "" || strings.Contains(path, "..") || strings.Contains(path, `\`) || strings.HasPrefix(path, "/") {
		setWhepCORS(w.Header())
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid WHEP path"})
		return
	}

	targetOrigin, err := url.Parse(s.cfg.MediaMTXWhepOrigin)
	if err != nil {
		setWhepCORS(w.Header())
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "WHEP upstream unavailable"})
		return
	}

	// OPTIONS preflight: probe upstream to collect ICE server Link headers.
	if r.Method == http.MethodOptions {
		reqCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		upstreamURL := s.cfg.MediaMTXWhepOrigin + "/" + path
		if r.URL.RawQuery != "" {
			upstreamURL += "?" + r.URL.RawQuery
		}
		upReq, err := http.NewRequestWithContext(reqCtx, http.MethodOptions, upstreamURL, nil)
		if err != nil {
			setWhepCORS(w.Header())
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "WHEP upstream unavailable"})
			return
		}
		for _, hName := range []string{"Content-Type", "Accept", "If-Match"} {
			if v := r.Header.Get(hName); v != "" {
				upReq.Header.Set(hName, v)
			}
		}
		resp, err := s.http.Do(upReq)
		if err != nil {
			setWhepCORS(w.Header())
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "WHEP upstream unavailable"})
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		link := normalizeWhepLink(resp.Header.Values("Link"))
		if link == "" {
			link = `<stun:stun.l.google.com:19302>; rel="ice-server"`
		}
		setWhepCORS(w.Header())
		w.Header().Set("Link", link)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	proxy := &httputil.ReverseProxy{
		Transport: s.http.Transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetOrigin)
			pr.Out.URL.Path = "/" + path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = r.URL.RawQuery
			// Only forward the safe WHEP headers (matches Dart BFF).
			pr.Out.Header = make(http.Header)
			for _, hName := range []string{"Content-Type", "Accept", "If-Match"} {
				if v := pr.In.Header.Get(hName); v != "" {
					pr.Out.Header.Set(hName, v)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			cleaned := make(http.Header)
			setWhepCORS(cleaned)
			for _, hName := range []string{"Content-Type", "Accept-Post", "ETag"} {
				if v := resp.Header.Get(hName); v != "" {
					cleaned.Set(hName, v)
				}
			}
			if links := resp.Header.Values("Link"); len(links) > 0 {
				cleaned.Set("Link", normalizeWhepLink(links))
			}
			if loc := resp.Header.Get("Location"); loc != "" {
				cleaned.Set("Location", remapWhepLocation(loc, s.cfg.MediaMTXWhepOrigin))
			}
			resp.Header = cleaned
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			setWhepCORS(rw.Header())
			writeJSON(rw, http.StatusBadGateway, map[string]any{"error": "WHEP upstream unavailable"})
		},
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	proxy.ServeHTTP(w, r.WithContext(reqCtx))
}

func (s *Server) mediamtxAPIOrigin() string {
	if s.cfg.MediaMTXAPIOrigin != "" {
		return s.cfg.MediaMTXAPIOrigin
	}
	return portSuffixRe.ReplaceAllString(s.cfg.MediaMTXWhepOrigin, ":9997")
}

func (s *Server) handleReturnFeedStatus(w http.ResponseWriter, r *http.Request) {
	if _, err := s.firebase.VerifyRequest(r); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}

	rawURL := r.URL.Query().Get("url")
	if rawURL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "url is required"})
		return
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid url"})
		return
	}

	rawSegs := strings.Split(parsed.Path, "/")
	segments := make([]string, 0, len(rawSegs))
	segSet := make(map[string]struct{}, len(rawSegs))
	for _, seg := range rawSegs {
		if seg != "" {
			segments = append(segments, seg)
			segSet[seg] = struct{}{}
		}
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.mediamtxAPIOrigin()+"/v3/paths/list", nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "return feed status failed: " + err.Error()})
		return
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("dashboard:")))
	req.Header.Set("Accept", "application/json")

	resp, err := s.http.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "return feed status failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": fmt.Sprintf("MediaMTX status %d", resp.StatusCode),
		})
		return
	}

	var decoded struct {
		Items []struct {
			Name  string `json:"name"`
			Ready bool   `json:"ready"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "return feed status failed: " + err.Error()})
		return
	}

	var (
		matchedPath string
		whepReady   bool
		sourceReady bool
		hasSource   bool
	)
	for _, item := range decoded.Items {
		if _, ok := segSet[item.Name]; !ok {
			continue
		}
		if matchedPath == "" || len(item.Name) > len(matchedPath) {
			matchedPath = item.Name
			whepReady = item.Ready
		}
	}
	if matchedPath == "" {
		for _, seg := range segments {
			if seg != "api" && seg != "v1" && seg != "bff" && seg != "whep" {
				matchedPath = seg
				break
			}
		}
	}
	if strings.HasSuffix(matchedPath, "_whep") {
		srcName := strings.TrimSuffix(matchedPath, "_whep")
		for _, item := range decoded.Items {
			if item.Name == srcName {
				hasSource = true
				sourceReady = item.Ready
				break
			}
		}
	}

	ready := whepReady && (!hasSource || sourceReady)
	var sourceReadyOut any
	if hasSource {
		sourceReadyOut = sourceReady
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ready":       ready,
		"path":        matchedPath,
		"whepReady":   whepReady,
		"sourceReady": sourceReadyOut,
	})
}

func (s *Server) handleSFXSign(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path   string `json:"path"`
		Expiry int64  `json:"expiry"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "SFX signing failed: " + err.Error()})
		return
	}
	if body.Expiry <= 0 {
		body.Expiry = 3600
	}

	signedURL, sig, expiresAt := auth.SignSFX(s.cfg.SFXSignKey, body.Path, body.Expiry, time.Now())
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"signedUrl": signedURL,
		"signature": sig,
		"expiresAt": expiresAt,
	})
}

func (s *Server) handleStreams(w http.ResponseWriter, r *http.Request) {
	streamID := r.PathValue("streamId")

	// Try internal Go mesh stream endpoint with HMAC handshake headers.
	reqCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.GoMeshURL+"/internal/stream/"+url.PathEscape(streamID), nil)
	if err == nil {
		req.Header.Set("X-Internal-Signature", r.Header.Get("X-Internal-Signature"))
		req.Header.Set("X-Internal-Timestamp", r.Header.Get("X-Internal-Timestamp"))
		req.Header.Set("X-User-ID", r.Header.Get("X-User-ID"))
		req.Header.Set("Accept", "application/json")
		if resp, err := s.http.Do(req); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				if json.Valid(body) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(body)
					return
				}
			}
		}
	}

	// Production fallback matching Dart MediaItem.toJson().
	defaultURL := "https://stream.salttelevision.com/tv1/stream/abr.m3u8"
	if streamID == "salt_tv_2" || streamID == "stream2" {
		defaultURL = "https://stream.salttelevision.com/tv2/live/abr.m3u8"
	}
	title := "Salt TV Channel 1"
	if streamID == "salt_tv_2" {
		title = "Salt TV Channel 2"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":           streamID,
		"title":        title,
		"description":  nil,
		"streamUrl":    defaultURL,
		"thumbnailUrl": nil,
		"isPremium":    false,
		"category":     "general",
	})
}

func (s *Server) handleBunnyCollections(w http.ResponseWriter, r *http.Request) {
	reqCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	target := fmt.Sprintf("https://video.bunnycdn.com/library/%s/collections?orderBy=date&includeThumbnails=true", url.PathEscape(s.cfg.BunnyLibraryID))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to fetch Bunny collections: " + err.Error()})
		return
	}
	req.Header.Set("AccessKey", s.cfg.BunnyAccessKey)
	req.Header.Set("Accept", "application/json")

	resp, err := s.http.Do(req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to fetch Bunny collections: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

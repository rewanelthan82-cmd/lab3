package directory

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Server implements the Haystack Directory & Request-Handling HTTP API.
type Server struct {
	cfg        Config
	db         *DB
	cache      *DirectoryCache
	httpClient *http.Client
	mux        *http.ServeMux
}

type PhotoReference struct {
	PhotoRecord
	URL            string  `json:"url"`
	DirectStoreURL string  `json:"direct_store_url"`
	DirectoryCache string  `json:"directory_cache,omitempty"`
	LookupTimeMs   float64 `json:"lookup_time_ms,omitempty"`
}

func NewServer(cfg Config, db *DB, cache *DirectoryCache) *Server {
	s := &Server{
		cfg:   cfg,
		db:    db,
		cache: cache,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		mux: http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("POST /api/photos", s.handleUploadPhoto)
	s.mux.HandleFunc("GET /api/photos", s.handleListPhotos)
	s.mux.HandleFunc("GET /api/photos/{photo_id}", s.handleGetPhotoReference)
	s.mux.HandleFunc("DELETE /api/photos/{photo_id}", s.handleDeletePhoto)
	s.mux.HandleFunc("GET /api/volumes", s.handleListVolumes)
	s.mux.HandleFunc("POST /api/volumes/{volume_id}/compact", s.handleCompactVolume)
	s.mux.HandleFunc("GET /api/stats", s.handleClusterStats)
	s.mux.HandleFunc("POST /api/caches/flush", s.handleFlushCaches)
}

func (s *Server) enrich(rec PhotoRecord) PhotoReference {
	storeURL := strings.TrimRight(rec.StoreURL, "/")
	if storeURL == "" {
		storeURL = s.cfg.StoreURL
	}
	rel := fmt.Sprintf("/store/%d/%d/%d", rec.VolumeID, rec.Cookie, rec.PhotoID)
	return PhotoReference{
		PhotoRecord:    rec,
		URL:            rel,
		DirectStoreURL: storeURL + rel,
	}
}

// randomCookie generates a cryptographically random 52-bit positive uint64
// (safe in JavaScript JSON numbers and 8-byte binary needle headers).
func randomCookie() (uint64, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, err
	}
	const mask52 = (uint64(1) << 52) - 1
	v := binary.BigEndian.Uint64(buf[:]) & mask52
	if v == 0 {
		v = 1
	}
	return v, nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	mongoStatus := s.db.HealthAndStats(r.Context())
	cacheStatus := s.cache.HealthAndStats(r.Context())
	storeStatus := s.fetchStoreJSON(r.Context(), s.cfg.StoreURL+"/health")

	overallOK := mongoStatus["status"] == "ok" && storeStatus["status"] == "ok"
	statusStr := "degraded"
	if overallOK {
		statusStr = "ok"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":               statusStr,
		"node_name":            s.cfg.NodeName,
		"configured_store_url": s.cfg.StoreURL,
		"mongodb":              mongoStatus,
		"directory_cache":      cacheStatus,
		"store_node":           storeStatus,
	})
}

func (s *Server) handleUploadPhoto(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes+1024*1024)
	if err := r.ParseMultipartForm(s.cfg.MaxUploadBytes); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid multipart upload: %v", err))
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing multipart field 'file'")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, s.cfg.MaxUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read uploaded file")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "uploaded file is empty")
		return
	}
	if int64(len(data)) > s.cfg.MaxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("file exceeds maximum size of %d bytes", s.cfg.MaxUploadBytes))
		return
	}

	vol, err := s.db.PickWriteVolume(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if vol == nil {
		writeError(w, http.StatusInsufficientStorage, "no write-enabled Haystack volumes available")
		return
	}

	filename := header.Filename
	if filename == "" {
		filename = "untitled"
	}
	contentType := header.Header.Get("Content-Type")
	if contentType == "" || contentType == "application/octet-stream" {
		if guessed := mime.TypeByExtension(filepath.Ext(filename)); guessed != "" {
			contentType = guessed
		} else {
			contentType = http.DetectContentType(data)
		}
	}

	photoID, err := s.db.NextPhotoID(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("allocate photo_id: %v", err))
		return
	}
	cookie, err := randomCookie()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("generate cookie: %v", err))
		return
	}

	// Forward binary payload over HTTP to the Haystack Store service
	storeURL := strings.TrimRight(vol.StoreURL, "/")
	q := url.Values{}
	q.Set("photo_id", strconv.FormatUint(photoID, 10))
	q.Set("cookie", strconv.FormatUint(cookie, 10))
	q.Set("content_type", contentType)

	targetURL := fmt.Sprintf("%s/internal/volumes/%d/photos?%s", storeURL, vol.VolumeID, q.Encode())
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(data))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		log.Printf("[ERROR] write photo %d to store %s failed: %v", photoID, storeURL, err)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("failed to persist photo to Haystack Store (%s): %v", storeURL, err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("Haystack Store returned %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody))))
		return
	}

	var storeAck struct {
		NodeName            string `json:"node_name"`
		Offset              int64  `json:"offset"`
		VolumeFileSizeBytes int64  `json:"volume_file_size_bytes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&storeAck); err != nil {
		writeError(w, http.StatusBadGateway, "invalid response from Haystack Store")
		return
	}

	storeNodeName := storeAck.NodeName
	if storeNodeName == "" {
		storeNodeName = vol.StoreNode
	}

	saved, err := s.db.InsertPhoto(r.Context(), PhotoRecord{
		PhotoID:      photoID,
		Cookie:       cookie,
		VolumeID:     vol.VolumeID,
		Filename:     filename,
		ContentType:  contentType,
		SizeBytes:    int64(len(data)),
		NeedleOffset: storeAck.Offset,
		StoreURL:     storeURL,
		StoreNode:    storeNodeName,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("persist directory metadata: %v", err))
		return
	}

	s.db.UpdateVolumeAfterWrite(r.Context(), vol.VolumeID, storeAck.VolumeFileSizeBytes)
	writeJSON(w, http.StatusCreated, s.enrich(saved))
}

func (s *Server) handleListPhotos(w http.ResponseWriter, r *http.Request) {
	limit := int64(50)
	skip := int64(0)
	if v, err := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64); err == nil && v >= 1 && v <= 200 {
		limit = v
	}
	if v, err := strconv.ParseInt(r.URL.Query().Get("skip"), 10, 64); err == nil && v >= 0 {
		skip = v
	}

	docs, err := s.db.ListPhotos(r.Context(), limit, skip)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]PhotoReference, 0, len(docs))
	for _, d := range docs {
		out = append(out, s.enrich(d))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(out),
		"photos": out,
	})
}

func (s *Server) handleGetPhotoReference(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	photoID, err := strconv.ParseUint(r.PathValue("photo_id"), 10, 64)
	if err != nil || photoID == 0 {
		writeError(w, http.StatusBadRequest, "invalid photo_id")
		return
	}

	// 1. Check Directory Redis Cache first
	if cached, status := s.cache.GetPhoto(r.Context(), photoID); status == "HIT" && cached != nil {
		elapsedMs := math.Round(float64(time.Since(start).Microseconds())/10.0) / 100.0
		w.Header().Set("X-Directory-Cache", "HIT")
		w.Header().Set("X-Lookup-Time-Ms", fmt.Sprintf("%.2f", elapsedMs))
		w.Header().Set("Access-Control-Expose-Headers", "X-Directory-Cache, X-Lookup-Time-Ms")
		ref := s.enrich(*cached)
		ref.DirectoryCache = "HIT"
		ref.LookupTimeMs = elapsedMs
		writeJSON(w, http.StatusOK, ref)
		return
	} else {
		// 2. Fall back to MongoDB directory store on cache MISS / BYPASS
		doc, dbErr := s.db.GetPhoto(r.Context(), photoID)
		if dbErr != nil {
			writeError(w, http.StatusInternalServerError, dbErr.Error())
			return
		}
		if doc == nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Photo %d not found", photoID))
			return
		}

		if status != "BYPASS" {
			s.cache.SetPhoto(r.Context(), *doc)
		}

		elapsedMs := math.Round(float64(time.Since(start).Microseconds())/10.0) / 100.0
		w.Header().Set("X-Directory-Cache", status)
		w.Header().Set("X-Lookup-Time-Ms", fmt.Sprintf("%.2f", elapsedMs))
		w.Header().Set("Access-Control-Expose-Headers", "X-Directory-Cache, X-Lookup-Time-Ms")
		ref := s.enrich(*doc)
		ref.DirectoryCache = status
		ref.LookupTimeMs = elapsedMs
		writeJSON(w, http.StatusOK, ref)
	}
}

func (s *Server) handleDeletePhoto(w http.ResponseWriter, r *http.Request) {
	photoID, err := strconv.ParseUint(r.PathValue("photo_id"), 10, 64)
	if err != nil || photoID == 0 {
		writeError(w, http.StatusBadRequest, "invalid photo_id")
		return
	}

	doc, err := s.db.GetPhoto(r.Context(), photoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if doc == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Photo %d not found", photoID))
		return
	}

	storeURL := strings.TrimRight(doc.StoreURL, "/")
	if storeURL == "" {
		storeURL = s.cfg.StoreURL
	}
	delURL := fmt.Sprintf("%s/internal/volumes/%d/photos/%d?cookie=%d",
		storeURL, doc.VolumeID, photoID, doc.Cookie)

	req, err := http.NewRequestWithContext(r.Context(), http.MethodDelete, delURL, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("failed to delete photo on Haystack Store (%s): %v", storeURL, err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("Haystack Store delete returned status %d", resp.StatusCode))
		return
	}

	_, _ = s.db.MarkPhotoDeleted(r.Context(), photoID)
	s.db.UpdateVolumeAfterDelete(r.Context(), doc.VolumeID)
	s.cache.DeletePhoto(r.Context(), photoID)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "deleted",
		"photo_id":  photoID,
		"volume_id": doc.VolumeID,
	})
}

func (s *Server) handleListVolumes(w http.ResponseWriter, r *http.Request) {
	logical, err := s.db.ListVolumes(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	physicalByID := make(map[int]any)
	var storeErr any = nil

	storeResp := s.fetchStoreJSON(r.Context(), s.cfg.StoreURL+"/internal/stats")
	if storeResp["status"] == "error" {
		storeErr = storeResp["error"]
	} else if rawVols, ok := storeResp["volumes"].([]any); ok {
		for _, item := range rawVols {
			if m, ok := item.(map[string]any); ok {
				if idFloat, ok := m["volume_id"].(float64); ok {
					physicalByID[int(idFloat)] = m
				}
			}
		}
	}

	merged := make([]map[string]any, 0, len(logical))
	for _, lv := range logical {
		merged = append(merged, map[string]any{
			"volume_id":          lv.VolumeID,
			"store_url":          lv.StoreURL,
			"store_node":         lv.StoreNode,
			"write_enabled":      lv.WriteEnabled,
			"max_size_bytes":     lv.MaxSizeBytes,
			"current_size_bytes": lv.CurrentSizeBytes,
			"photo_count":        lv.PhotoCount,
			"created_at":         lv.CreatedAt,
			"physical":           physicalByID[lv.VolumeID],
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"volumes":     merged,
		"store_error": storeErr,
	})
}

func (s *Server) handleCompactVolume(w http.ResponseWriter, r *http.Request) {
	volumeID, err := strconv.Atoi(r.PathValue("volume_id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid volume_id")
		return
	}

	vol, err := s.db.GetVolume(r.Context(), volumeID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if vol == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Volume %d not found", volumeID))
		return
	}

	storeURL := strings.TrimRight(vol.StoreURL, "/")
	if storeURL == "" {
		storeURL = s.cfg.StoreURL
	}

	req, err := http.NewRequestWithContext(
		r.Context(),
		http.MethodPost,
		fmt.Sprintf("%s/internal/volumes/%d/compact", storeURL, volumeID),
		nil,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("compaction failed on %s: %v", storeURL, err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("store compact returned %d", resp.StatusCode))
		return
	}

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		writeError(w, http.StatusBadGateway, "invalid compact response from store")
		return
	}

	newSize := int64(0)
	if v, ok := result["new_size_bytes"].(float64); ok {
		newSize = int64(v)
	}
	activeNeedles := 0
	if v, ok := result["active_needles"].(float64); ok {
		activeNeedles = int(v)
	}

	s.db.UpdateVolumeAfterCompact(r.Context(), volumeID, newSize, activeNeedles)
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleClusterStats(w http.ResponseWriter, r *http.Request) {
	storeStats := s.fetchStoreJSON(r.Context(), s.cfg.StoreURL+"/internal/stats")
	if storeStats["status"] != "error" {
		storeStats["status"] = "ok"
	}
	storeStats["store_url"] = s.cfg.StoreURL

	writeJSON(w, http.StatusOK, map[string]any{
		"directory_node": map[string]any{
			"node_name":       s.cfg.NodeName,
			"mongodb":         s.db.HealthAndStats(r.Context()),
			"directory_cache": s.cache.HealthAndStats(r.Context()),
		},
		"store_node": storeStats,
	})
}

func (s *Server) handleFlushCaches(w http.ResponseWriter, r *http.Request) {
	target := r.URL.Query().Get("target")
	if target == "" {
		target = "all"
	}
	if target != "all" && target != "directory" && target != "photo" {
		writeError(w, http.StatusBadRequest, "target must be 'all', 'directory', or 'photo'")
		return
	}

	res := map[string]any{"target": target}
	if target == "all" || target == "directory" {
		if err := s.cache.Flush(r.Context()); err != nil {
			res["directory_cache"] = "error"
		} else {
			res["directory_cache"] = "flushed"
		}
	}
	if target == "all" || target == "photo" {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, s.cfg.StoreURL+"/internal/cache/flush", nil)
		resp, err := s.httpClient.Do(req)
		if err != nil {
			res["photo_cache"] = fmt.Sprintf("error: %v", err)
		} else {
			defer resp.Body.Close()
			var body map[string]any
			if json.NewDecoder(resp.Body).Decode(&body) == nil && body["status"] != nil {
				res["photo_cache"] = body["status"]
			} else {
				res["photo_cache"] = "flushed"
			}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) fetchStoreJSON(ctx context.Context, targetURL string) map[string]any {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return map[string]any{"status": "error", "error": err.Error()}
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return map[string]any{"status": "error", "store_url": s.cfg.StoreURL, "error": err.Error()}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return map[string]any{
			"status":    "error",
			"store_url": s.cfg.StoreURL,
			"error":     fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return map[string]any{"status": "error", "store_url": s.cfg.StoreURL, "error": err.Error()}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{"detail": detail})
}

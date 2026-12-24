//go:build integration

package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func baseURL() string {
	if u := strings.TrimSpace(os.Getenv("HAYSTACK_BASE_URL")); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "http://localhost:8080"
}

type uploadResp struct {
	PhotoID  uint64 `json:"photo_id"`
	Cookie   uint64 `json:"cookie"`
	VolumeID int    `json:"volume_id"`
	URL      string `json:"url"`
}

func uploadTestPhoto(t *testing.T, client *http.Client, base, filename string, payload []byte) uploadResp {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, base+"/api/photos", &body)
	if err != nil {
		t.Fatalf("new upload req: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("upload request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201 Created, got %d: %s", resp.StatusCode, string(b))
	}

	var out uploadResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	return out
}

func TestHaystackEndToEnd(t *testing.T) {
	base := baseURL()
	client := &http.Client{Timeout: 10 * time.Second}

	// 1. NGINX Front-End UI check
	resp, err := client.Get(base + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	uiBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Proxy-By") != "NGINX-Haystack-FrontEnd" {
		t.Fatalf("missing NGINX X-Proxy-By header: %q", resp.Header.Get("X-Proxy-By"))
	}
	if !bytes.Contains(uiBody, []byte("Haystack File System")) {
		t.Fatalf("UI HTML missing expected title")
	}

	// 2. Full Cluster Health Check
	resp, err = client.Get(base + "/api/health")
	if err != nil {
		t.Fatalf("GET /api/health failed: %v", err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	if health["status"] != "ok" {
		t.Fatalf("cluster not healthy: %+v", health)
	}

	// Flush both caches for deterministic MISS -> HIT checks
	flushReq, _ := http.NewRequest(http.MethodPost, base+"/api/caches/flush?target=all", nil)
	flushResp, err := client.Do(flushReq)
	if err != nil || flushResp.StatusCode != http.StatusOK {
		t.Fatalf("flush caches failed: err=%v", err)
	}
	flushResp.Body.Close()

	// 3. Upload 3 photos and verify round-robin across volumes 1 & 2
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	type item struct {
		meta    uploadResp
		payload []byte
	}
	uploaded := make([]item, 0, 3)
	volsSeen := make(map[int]bool)

	for i := 0; i < 3; i++ {
		payload := append(append([]byte(nil), pngHeader...), bytes.Repeat([]byte(fmt.Sprintf("GO_HAYSTACK_%d_", i)), 180)...)
		meta := uploadTestPhoto(t, client, base, fmt.Sprintf("test_%d.png", i), payload)
		uploaded = append(uploaded, item{meta: meta, payload: payload})
		volsSeen[meta.VolumeID] = true
	}
	if len(volsSeen) < 2 {
		t.Fatalf("expected round-robin across at least 2 volumes, saw %+v", volsSeen)
	}

	// 4. Directory Lookup: Redis Directory Cache MISS -> HIT
	p0 := uploaded[0]
	r1, err := client.Get(fmt.Sprintf("%s/api/photos/%d", base, p0.meta.PhotoID))
	if err != nil {
		t.Fatalf("dir lookup 1 failed: %v", err)
	}
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK || r1.Header.Get("X-Directory-Cache") != "MISS" {
		t.Fatalf("expected Directory Cache MISS, got status=%d header=%q",
			r1.StatusCode, r1.Header.Get("X-Directory-Cache"))
	}

	r2, err := client.Get(fmt.Sprintf("%s/api/photos/%d", base, p0.meta.PhotoID))
	if err != nil {
		t.Fatalf("dir lookup 2 failed: %v", err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK || r2.Header.Get("X-Directory-Cache") != "HIT" {
		t.Fatalf("expected Directory Cache HIT, got status=%d header=%q",
			r2.StatusCode, r2.Header.Get("X-Directory-Cache"))
	}

	// 5. Store Fetch via NGINX /store/: Photo Cache MISS -> HIT
	s1, err := client.Get(base + p0.meta.URL)
	if err != nil {
		t.Fatalf("store fetch 1 failed: %v", err)
	}
	data1, _ := io.ReadAll(s1.Body)
	s1.Body.Close()
	if s1.StatusCode != http.StatusOK || s1.Header.Get("X-Photo-Cache") != "MISS" {
		t.Fatalf("expected Photo Cache MISS, got status=%d header=%q",
			s1.StatusCode, s1.Header.Get("X-Photo-Cache"))
	}
	if s1.Header.Get("X-Needle-Offset") == "" {
		t.Fatalf("expected X-Needle-Offset header on disk read")
	}
	if !bytes.Equal(data1, p0.payload) {
		t.Fatalf("cold store payload mismatch")
	}

	s2, err := client.Get(base + p0.meta.URL)
	if err != nil {
		t.Fatalf("store fetch 2 failed: %v", err)
	}
	data2, _ := io.ReadAll(s2.Body)
	s2.Body.Close()
	if s2.StatusCode != http.StatusOK || s2.Header.Get("X-Photo-Cache") != "HIT" {
		t.Fatalf("expected Photo Cache HIT, got status=%d header=%q",
			s2.StatusCode, s2.Header.Get("X-Photo-Cache"))
	}
	if !bytes.Equal(data2, p0.payload) {
		t.Fatalf("cached store payload mismatch")
	}

	// 6. Wrong cookie must return 403 Forbidden
	badCookieURL := fmt.Sprintf("%s/store/%d/%d/%d", base, p0.meta.VolumeID, p0.meta.Cookie+1, p0.meta.PhotoID)
	badResp, err := client.Get(badCookieURL)
	if err != nil {
		t.Fatalf("bad cookie req failed: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on wrong cookie, got %d", badResp.StatusCode)
	}

	// 7. Soft-Delete evicts both caches and returns 404 on Directory & Store
	delReq, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/api/photos/%d", base, p0.meta.PhotoID), nil)
	delResp, err := client.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete photo failed: err=%v", err)
	}
	delResp.Body.Close()

	afterDir, _ := client.Get(fmt.Sprintf("%s/api/photos/%d", base, p0.meta.PhotoID))
	afterDir.Body.Close()
	if afterDir.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 in directory after delete, got %d", afterDir.StatusCode)
	}

	afterStore, _ := client.Get(base + p0.meta.URL)
	afterStore.Body.Close()
	if afterStore.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 in store after delete, got %d", afterStore.StatusCode)
	}

	// 8. Compact volume reclaims deleted needle bytes & keeps surviving photos intact
	cmpReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/volumes/%d/compact", base, p0.meta.VolumeID), nil)
	cmpResp, err := client.Do(cmpReq)
	if err != nil {
		t.Fatalf("compact request failed: %v", err)
	}
	var cmpRes struct {
		OldSizeBytes     int64 `json:"old_size_bytes"`
		NewSizeBytes     int64 `json:"new_size_bytes"`
		ReclaimedBytes   int64 `json:"reclaimed_bytes"`
		ReclaimedNeedles int   `json:"reclaimed_needles"`
	}
	_ = json.NewDecoder(cmpResp.Body).Decode(&cmpRes)
	cmpResp.Body.Close()
	if cmpResp.StatusCode != http.StatusOK || cmpRes.ReclaimedNeedles < 1 || cmpRes.ReclaimedBytes <= 0 {
		t.Fatalf("unexpected compact result (status=%d): %+v", cmpResp.StatusCode, cmpRes)
	}

	// Flush photo cache to guarantee surviving photos are read fresh from compacted `.haystack` file
	fpReq, _ := http.NewRequest(http.MethodPost, base+"/api/caches/flush?target=photo", nil)
	fpResp, _ := client.Do(fpReq)
	fpResp.Body.Close()

	for _, u := range uploaded[1:] {
		sr, err := client.Get(base + u.meta.URL)
		if err != nil {
			t.Fatalf("fetch surviving photo %d failed: %v", u.meta.PhotoID, err)
		}
		got, _ := io.ReadAll(sr.Body)
		sr.Body.Close()
		if sr.StatusCode != http.StatusOK || sr.Header.Get("X-Photo-Cache") != "MISS" || !bytes.Equal(got, u.payload) {
			t.Fatalf("surviving photo %d failed post-compact verification (status=%d cache=%q)",
				u.meta.PhotoID, sr.StatusCode, sr.Header.Get("X-Photo-Cache"))
		}
	}

	// Cleanup remaining test photos
	for _, u := range uploaded[1:] {
		dr, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/api/photos/%d", base, u.meta.PhotoID), nil)
		if resp, err := client.Do(dr); err == nil {
			resp.Body.Close()
		}
	}
}

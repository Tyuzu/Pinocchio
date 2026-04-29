// main.go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	ctx = context.Background()

	mediaDir   = getEnv("MEDIA_DIR", "C:/netdrv")
	indexFile  = getEnv("INDEX_FILE", "./index.html")
	addr       = getEnv("ADDR", ":8080")
	redisAddr  = getEnv("REDIS_ADDR", "localhost:6379")
	rdb        = redis.NewClient(&redis.Options{Addr: redisAddr})
	sep        = string(os.PathSeparator)
	tagCleaner = regexp.MustCompile(`[^a-z0-9\-]+`)

	supportedImageExt = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true,
	}
	supportedVideoExt = map[string]bool{
		".mp4": true, ".webm": true, ".mov": true, ".m4v": true, ".ogg": true,
	}
)

type MediaDetail struct {
	File        string   `json:"file"`
	Type        string   `json:"type"`
	URL         string   `json:"url"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Boards      []string `json:"boards,omitempty"`
}

type SearchResult struct {
	File        string   `json:"file"`
	Type        string   `json:"type"`
	URL         string   `json:"url"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Score       int      `json:"score"`
}

type BoardSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	Cover       string `json:"cover"`
	CoverURL    string `json:"cover_url"`
	CoverType   string `json:"cover_type"`
	PinCount    int64  `json:"pin_count"`
}

type BoardPin struct {
	File string `json:"file"`
	Type string `json:"type"`
	URL  string `json:"url"`
}

type BoardDetail struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	CreatedAt   string     `json:"created_at"`
	UpdatedAt   string     `json:"updated_at"`
	Cover       string     `json:"cover"`
	CoverURL    string     `json:"cover_url"`
	CoverType   string     `json:"cover_type"`
	Pins        []BoardPin `json:"pins"`
}

type SaveRequest struct {
	File        string   `json:"file"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	BoardID     string   `json:"board_id"`
}

type CreateBoardRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type AddPinRequest struct {
	BoardID string `json:"board_id"`
	File    string `json:"file"`
}

func main() {
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		log.Fatal(err)
	}

	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Printf("redis ping failed: %v", err)
	}

	rand.Seed(time.Now().UnixNano())

	mux := http.NewServeMux()
	mux.HandleFunc("/", indexHandler)
	mux.HandleFunc("/media/", mediaHandler)

	mux.HandleFunc("/api/random", randomHandler)
	mux.HandleFunc("/api/get", getMediaHandler)
	mux.HandleFunc("/api/save", saveHandler)
	mux.HandleFunc("/api/search", searchByTagsHandler)
	mux.HandleFunc("/api/related", relatedHandler)
	mux.HandleFunc("/api/trending", trendingHandler)

	mux.HandleFunc("/api/boards/create", createBoardHandler)
	mux.HandleFunc("/api/boards/list", listBoardsHandler)
	mux.HandleFunc("/api/boards/get", getBoardHandler)
	mux.HandleFunc("/api/boards/add-pin", addPinToBoardHandler)

	log.Printf("listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, cors(mux)))
}

func getEnv(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func indexHandler(w http.ResponseWriter, r *http.Request) {
	http.ServeFile(w, r, indexFile)
}

func randomHandler(w http.ResponseWriter, r *http.Request) {
	items, err := listMedia()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(items) == 0 {
		http.Error(w, "no media files found", http.StatusNotFound)
		return
	}

	item := items[rand.Intn(len(items))]
	writeJSON(w, getMediaDetail(item.File, item.Type))
}

func getMediaHandler(w http.ResponseWriter, r *http.Request) {
	file := r.URL.Query().Get("file")
	if file == "" {
		http.Error(w, "missing file", http.StatusBadRequest)
		return
	}

	typ := detectType(file)
	writeJSON(w, getMediaDetail(file, typ))
}

func saveHandler(w http.ResponseWriter, r *http.Request) {
	var req SaveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	cleanFile, err := safeMediaRelative(req.File)
	if err != nil {
		http.Error(w, "invalid file", http.StatusBadRequest)
		return
	}

	typ := detectType(cleanFile)
	if typ == "unknown" {
		http.Error(w, "unsupported file type", http.StatusBadRequest)
		return
	}

	mediaKey := "media:" + cleanFile
	oldTags, _ := rdb.SMembers(ctx, mediaKey+":tags").Result()
	newTags := normalizeTags(req.Tags)

	boardID := strings.TrimSpace(req.BoardID)
	useBoard := boardID != ""

	if useBoard {
		exists, err := rdb.Exists(ctx, "board:"+boardID).Result()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if exists == 0 {
			http.Error(w, "board not found", http.StatusBadRequest)
			return
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	pipe := rdb.TxPipeline()

	pipe.HSet(ctx, mediaKey, map[string]any{
		"file":        cleanFile,
		"type":        typ,
		"title":       req.Title,
		"description": req.Description,
		"updated_at":  now,
	})

	pipe.Del(ctx, mediaKey+":tags")
	for _, tag := range newTags {
		pipe.SAdd(ctx, mediaKey+":tags", tag)
		pipe.SAdd(ctx, "tag:"+tag, cleanFile)
		pipe.SAdd(ctx, "tags:all", tag)
		pipe.ZIncrBy(ctx, "tags:trending", 1, tag)
	}

	for _, oldTag := range oldTags {
		if !contains(newTags, oldTag) {
			pipe.SRem(ctx, "tag:"+oldTag, cleanFile)
		}
	}

	if useBoard {
		pipe.ZAdd(ctx, "board:"+boardID+":pins", redis.Z{
			Score:  float64(time.Now().Unix()),
			Member: cleanFile,
		})
		pipe.SAdd(ctx, "media:"+cleanFile+":boards", boardID)
		pipe.HSet(ctx, "board:"+boardID, map[string]any{
			"cover":      cleanFile,
			"cover_type": typ,
			"updated_at": now,
		})
	}

	if _, err := pipe.Exec(ctx); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{
		"ok":       true,
		"file":     cleanFile,
		"tags":     newTags,
		"board_id": boardID,
	})
}

func searchByTagsHandler(w http.ResponseWriter, r *http.Request) {
	rawTags := r.URL.Query()["tag"]
	tags := normalizeTags(rawTags)
	if len(tags) == 0 {
		http.Error(w, "missing tag", http.StatusBadRequest)
		return
	}

	score := map[string]int{}
	for _, tag := range tags {
		files, err := rdb.SMembers(ctx, "tag:"+tag).Result()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, f := range files {
			score[f]++
		}
	}

	results := make([]SearchResult, 0, len(score))
	for file, s := range score {
		typ := detectType(file)
		detail := getMediaDetail(file, typ)
		results = append(results, SearchResult{
			File:        detail.File,
			Type:        detail.Type,
			URL:         detail.URL,
			Title:       detail.Title,
			Description: detail.Description,
			Tags:        detail.Tags,
			Score:       s,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		return results[i].File < results[j].File
	})

	writeJSON(w, results)
}

func relatedHandler(w http.ResponseWriter, r *http.Request) {
	file := r.URL.Query().Get("file")
	if file == "" {
		http.Error(w, "missing file", http.StatusBadRequest)
		return
	}

	tags := getTagsForFile(file)
	if len(tags) == 0 {
		writeJSON(w, []SearchResult{})
		return
	}

	score := map[string]int{}
	for _, tag := range tags {
		files, err := rdb.SMembers(ctx, "tag:"+tag).Result()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, f := range files {
			if f == file {
				continue
			}
			score[f]++
		}
	}

	results := make([]SearchResult, 0, len(score))
	for f, s := range score {
		typ := detectType(f)
		detail := getMediaDetail(f, typ)
		results = append(results, SearchResult{
			File:        detail.File,
			Type:        detail.Type,
			URL:         detail.URL,
			Title:       detail.Title,
			Description: detail.Description,
			Tags:        detail.Tags,
			Score:       s,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		return results[i].File < results[j].File
	})

	writeJSON(w, results)
}

func trendingHandler(w http.ResponseWriter, r *http.Request) {
	tags, err := rdb.ZRevRange(ctx, "tags:trending", 0, 19).Result()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, tags)
}

func createBoardHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req CreateBoardRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		http.Error(w, "board name required", http.StatusBadRequest)
		return
	}

	id := fmt.Sprintf("%d", time.Now().UnixNano())
	now := time.Now().UTC().Format(time.RFC3339)

	if err := rdb.HSet(ctx, "board:"+id, map[string]any{
		"id":          id,
		"name":        name,
		"description": req.Description,
		"created_at":  now,
		"updated_at":  now,
	}).Err(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if err := rdb.SAdd(ctx, "boards:all", id).Err(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{"ok": true, "id": id})
}

func listBoardsHandler(w http.ResponseWriter, r *http.Request) {
	ids, err := rdb.SMembers(ctx, "boards:all").Result()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	out := make([]BoardSummary, 0, len(ids))
	for _, id := range ids {
		h, _ := rdb.HGetAll(ctx, "board:"+id).Result()
		cnt, _ := rdb.ZCard(ctx, "board:"+id+":pins").Result()

		cover := h["cover"]
		coverType := h["cover_type"]
		coverURL := ""
		if cover != "" {
			if safeCover, err := safeMediaRelative(cover); err == nil {
				coverURL = "/media/" + urlPathEscape(safeCover)
			}
		}

		out = append(out, BoardSummary{
			ID:          id,
			Name:        h["name"],
			Description: h["description"],
			CreatedAt:   h["created_at"],
			UpdatedAt:   h["updated_at"],
			Cover:       cover,
			CoverURL:    coverURL,
			CoverType:   coverType,
			PinCount:    cnt,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt
	})

	writeJSON(w, out)
}

func getBoardHandler(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}

	meta, err := rdb.HGetAll(ctx, "board:"+id).Result()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(meta) == 0 {
		http.Error(w, "board not found", http.StatusNotFound)
		return
	}

	files, err := rdb.ZRevRange(ctx, "board:"+id+":pins", 0, -1).Result()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	pins := make([]BoardPin, 0, len(files))
	for _, file := range files {
		typ := detectType(file)
		safeFile, err := safeMediaRelative(file)
		if err != nil {
			continue
		}
		pins = append(pins, BoardPin{
			File: file,
			Type: typ,
			URL:  "/media/" + urlPathEscape(safeFile),
		})
	}

	cover := meta["cover"]
	coverURL := ""
	if cover != "" {
		if safeCover, err := safeMediaRelative(cover); err == nil {
			coverURL = "/media/" + urlPathEscape(safeCover)
		}
	}

	writeJSON(w, BoardDetail{
		ID:          id,
		Name:        meta["name"],
		Description: meta["description"],
		CreatedAt:   meta["created_at"],
		UpdatedAt:   meta["updated_at"],
		Cover:       cover,
		CoverURL:    coverURL,
		CoverType:   meta["cover_type"],
		Pins:        pins,
	})
}

func addPinToBoardHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req AddPinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	boardID := strings.TrimSpace(req.BoardID)
	if boardID == "" {
		http.Error(w, "board_id required", http.StatusBadRequest)
		return
	}

	file, err := safeMediaRelative(req.File)
	if err != nil {
		http.Error(w, "invalid file", http.StatusBadRequest)
		return
	}

	exists, err := rdb.Exists(ctx, "board:"+boardID).Result()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if exists == 0 {
		http.Error(w, "board not found", http.StatusBadRequest)
		return
	}

	typ := detectType(file)
	now := time.Now().UTC().Format(time.RFC3339)

	pipe := rdb.TxPipeline()
	pipe.ZAdd(ctx, "board:"+boardID+":pins", redis.Z{
		Score:  float64(time.Now().Unix()),
		Member: file,
	})
	pipe.SAdd(ctx, "media:"+file+":boards", boardID)
	pipe.HSet(ctx, "board:"+boardID, map[string]any{
		"cover":      file,
		"cover_type": typ,
		"updated_at": now,
	})
	if _, err := pipe.Exec(ctx); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{"ok": true})
}

func mediaHandler(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/media/")
	file, err := safeMediaRelative(rel)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	full := filepath.Join(mediaDir, filepath.FromSlash(file))
	http.ServeFile(w, r, full)
}

func getMediaDetail(file, typ string) MediaDetail {
	safeFile, err := safeMediaRelative(file)
	if err != nil {
		safeFile = filepath.ToSlash(file)
	}

	meta, _ := rdb.HGetAll(ctx, "media:"+safeFile).Result()
	tags := getTagsForFile(safeFile)
	boards, _ := rdb.SMembers(ctx, "media:"+safeFile+":boards").Result()

	urlStr := ""
	if safeFile != "" {
		urlStr = "/media/" + urlPathEscape(safeFile)
	}

	return MediaDetail{
		File:        safeFile,
		Type:        typ,
		URL:         urlStr,
		Title:       meta["title"],
		Description: meta["description"],
		Tags:        tags,
		Boards:      boards,
	}
}

func getTagsForFile(file string) []string {
	tags, err := rdb.SMembers(ctx, "media:"+file+":tags").Result()
	if err != nil {
		return []string{}
	}
	sort.Strings(tags)
	return tags
}

func listMedia() ([]MediaDetail, error) {
	var items []MediaDetail

	err := filepath.WalkDir(mediaDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}

		rel, err := filepath.Rel(mediaDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		typ := detectType(rel)
		if typ == "unknown" {
			return nil
		}

		items = append(items, MediaDetail{
			File: rel,
			Type: typ,
			URL:  "/media/" + urlPathEscape(rel),
		})
		return nil
	})

	return items, err
}

func detectType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case supportedImageExt[ext]:
		return "image"
	case supportedVideoExt[ext]:
		return "video"
	default:
		return "unknown"
	}
}

func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}

	for _, raw := range tags {
		raw = strings.ToLower(strings.TrimSpace(raw))
		raw = strings.ReplaceAll(raw, " ", "-")
		raw = tagCleaner.ReplaceAllString(raw, "-")
		raw = strings.Trim(raw, "-")
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		out = append(out, raw)
	}

	sort.Strings(out)
	return out
}

func safeMediaRelative(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("empty path")
	}

	rel = filepath.FromSlash(rel)
	rel = filepath.Clean(rel)

	if rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+sep) {
		return "", fmt.Errorf("invalid path")
	}

	full := filepath.Join(mediaDir, rel)
	absMedia, err := filepath.Abs(mediaDir)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}

	ok, err := isWithinBase(absMedia, absFull)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("invalid path")
	}

	return filepath.ToSlash(rel), nil
}

func isWithinBase(base, target string) (bool, error) {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false, err
	}
	if rel == "." {
		return true, nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+sep) {
		return false, nil
	}
	return true, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func urlPathEscape(p string) string {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

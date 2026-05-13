package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ObjectMeta struct {
	Size        int64             `json:"size"`
	ContentType string            `json:"content_type"`
	MD5         string            `json:"md5"`
	UploadTime  time.Time         `json:"upload_time"`
	Metadata    map[string]string `json:"metadata"`
}

type MultipartUpload struct {
	UploadID   string            `json:"upload_id"`
	Bucket     string            `json:"bucket"`
	Object     string            `json:"object"`
	Initiated  time.Time         `json:"initiated"`
	Parts      map[int]PartInfo  `json:"parts"`
}

type PartInfo struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
	Size       int64  `json:"size"`
}

type Server struct {
	dataDir        string
	objectLocks    map[string]*sync.RWMutex
	objectLocksMux sync.Mutex
	uploads        map[string]*MultipartUpload
	uploadsMux     sync.RWMutex
}

func NewServer(dataDir string) *Server {
	return &Server{
		dataDir:     dataDir,
		objectLocks: make(map[string]*sync.RWMutex),
		uploads:     make(map[string]*MultipartUpload),
	}
}

func (s *Server) getObjectLock(key string) *sync.RWMutex {
	s.objectLocksMux.Lock()
	defer s.objectLocksMux.Unlock()
	if lock, exists := s.objectLocks[key]; exists {
		return lock
	}
	lock := &sync.RWMutex{}
	s.objectLocks[key] = lock
	return lock
}

func (s *Server) lockObject(key string) {
	s.getObjectLock(key).Lock()
}

func (s *Server) unlockObject(key string) {
	s.getObjectLock(key).Unlock()
}

func (s *Server) rLockObject(key string) {
	s.getObjectLock(key).RLock()
}

func (s *Server) rUnlockObject(key string) {
	s.getObjectLock(key).RUnlock()
}

func (s *Server) getBucketPath(bucket string) string {
	return filepath.Join(s.dataDir, bucket)
}

func (s *Server) getObjectPath(bucket, object string) string {
	return filepath.Join(s.dataDir, bucket, object)
}

func (s *Server) getMetaPath(bucket, object string) string {
	return filepath.Join(s.dataDir, bucket, object+".meta")
}

func (s *Server) saveMeta(bucket, object string, meta *ObjectMeta) error {
	metaPath := s.getMetaPath(bucket, object)
	if err := os.MkdirAll(filepath.Dir(metaPath), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(metaPath, data, 0644)
}

func (s *Server) loadMeta(bucket, object string) (*ObjectMeta, error) {
	metaPath := s.getMetaPath(bucket, object)
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, err
	}
	var meta ObjectMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func (s *Server) listBuckets() ([]string, error) {
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		return nil, err
	}
	var buckets []string
	for _, entry := range entries {
		if entry.IsDir() {
			buckets = append(buckets, entry.Name())
		}
	}
	sort.Strings(buckets)
	return buckets, nil
}

func (s *Server) createBucket(bucket string) error {
	path := s.getBucketPath(bucket)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("bucket already exists")
	}
	return os.MkdirAll(path, 0755)
}

func (s *Server) deleteBucket(bucket string) error {
	path := s.getBucketPath(bucket)
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("bucket not empty")
	}
	return os.Remove(path)
}

func (s *Server) listObjects(bucket, prefix, marker string, maxKeys int) ([]string, bool, error) {
	bucketPath := s.getBucketPath(bucket)
	var objects []string

	err := filepath.Walk(bucketPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		relPath, err := filepath.Rel(bucketPath, path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(relPath, ".meta") {
			return nil
		}
		if strings.HasPrefix(relPath, prefix) {
			objects = append(objects, relPath)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}

	sort.Strings(objects)

	startIdx := 0
	for i, obj := range objects {
		if obj > marker {
			startIdx = i
			break
		}
		if i == len(objects)-1 {
			startIdx = len(objects)
		}
	}
	objects = objects[startIdx:]

	isTruncated := false
	if len(objects) > maxKeys {
		objects = objects[:maxKeys]
		isTruncated = true
	}
	return objects, isTruncated, nil
}

func (s *Server) putObject(bucket, object string, r io.Reader, contentMD5 string, contentType string, metadata map[string]string) (string, error) {
	key := bucket + "/" + object
	s.lockObject(key)
	defer s.unlockObject(key)

	objPath := s.getObjectPath(bucket, object)
	metaPath := s.getMetaPath(bucket, object)
	tempMetaPath := metaPath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(objPath), 0755); err != nil {
		return "", err
	}

	hash := md5.New()
	tempPath := objPath + ".tmp"
	f, err := os.Create(tempPath)
	if err != nil {
		return "", err
	}

	writer := io.MultiWriter(f, hash)
	size, err := io.Copy(writer, r)
	if err != nil {
		f.Close()
		os.Remove(tempPath)
		return "", err
	}
	f.Close()

	etag := hex.EncodeToString(hash.Sum(nil))
	if contentMD5 != "" {
		decodedMD5, err := hex.DecodeString(contentMD5)
		if err != nil {
			os.Remove(tempPath)
			return "", fmt.Errorf("invalid Content-MD5")
		}
		if etag != hex.EncodeToString(decodedMD5) {
			os.Remove(tempPath)
			return "", fmt.Errorf("MD5 mismatch")
		}
	}

	meta := &ObjectMeta{
		Size:        size,
		ContentType: contentType,
		MD5:         etag,
		UploadTime:  time.Now(),
		Metadata:    metadata,
	}
	metaData, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		os.Remove(tempPath)
		return "", err
	}
	if err := os.WriteFile(tempMetaPath, metaData, 0644); err != nil {
		os.Remove(tempPath)
		return "", err
	}

	if err := os.Rename(tempMetaPath, metaPath); err != nil {
		os.Remove(tempPath)
		os.Remove(tempMetaPath)
		return "", err
	}

	if err := os.Rename(tempPath, objPath); err != nil {
		os.Remove(tempPath)
		os.Remove(metaPath)
		return "", err
	}

	return etag, nil
}

func (s *Server) getObject(bucket, object string, w http.ResponseWriter, rangeHeader string) error {
	key := bucket + "/" + object
	s.rLockObject(key)
	defer s.rUnlockObject(key)

	objPath := s.getObjectPath(bucket, object)
	meta, err := s.loadMeta(bucket, object)
	if err != nil {
		return err
	}

	f, err := os.Open(objPath)
	if err != nil {
		return err
	}
	defer f.Close()

	w.Header().Set("ETag", `"`+meta.MD5+`"`)
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Last-Modified", meta.UploadTime.Format(http.TimeFormat))

	for k, v := range meta.Metadata {
		w.Header().Set("X-Amz-Meta-"+k, v)
	}

	var start, end int64 = 0, meta.Size - 1
	if rangeHeader != "" {
		if strings.HasPrefix(rangeHeader, "bytes=") {
			rangeParts := strings.Split(rangeHeader[6:], "-")
			if len(rangeParts) == 2 {
				if rangeParts[0] != "" {
					start, _ = strconv.ParseInt(rangeParts[0], 10, 64)
				}
				if rangeParts[1] != "" {
					end, _ = strconv.ParseInt(rangeParts[1], 10, 64)
				}
			}
		}
		if start >= meta.Size || end >= meta.Size || start > end {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return nil
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, meta.Size))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		f.Seek(start, 0)
		io.CopyN(w, f, end-start+1)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
		w.WriteHeader(http.StatusOK)
		io.Copy(w, f)
	}
	return nil
}

func (s *Server) headObject(bucket, object string, w http.ResponseWriter) error {
	key := bucket + "/" + object
	s.rLockObject(key)
	defer s.rUnlockObject(key)

	meta, err := s.loadMeta(bucket, object)
	if err != nil {
		return err
	}

	w.Header().Set("ETag", `"`+meta.MD5+`"`)
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	w.Header().Set("Last-Modified", meta.UploadTime.Format(http.TimeFormat))
	for k, v := range meta.Metadata {
		w.Header().Set("X-Amz-Meta-"+k, v)
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) deleteObject(bucket, object string) error {
	key := bucket + "/" + object
	s.lockObject(key)
	defer s.unlockObject(key)

	objPath := s.getObjectPath(bucket, object)
	metaPath := s.getMetaPath(bucket, object)

	if err := os.Remove(objPath); err != nil {
		return err
	}
	os.Remove(metaPath)
	return nil
}

func (s *Server) initMultipartUpload(bucket, object string, contentType string, metadata map[string]string) (string, error) {
	uploadID := fmt.Sprintf("%x", time.Now().UnixNano())
	upload := &MultipartUpload{
		UploadID:  uploadID,
		Bucket:    bucket,
		Object:    object,
		Initiated: time.Now(),
		Parts:     make(map[int]PartInfo),
	}
	s.uploadsMux.Lock()
	s.uploads[uploadID] = upload
	s.uploadsMux.Unlock()
	return uploadID, nil
}

func (s *Server) uploadPart(uploadID string, partNumber int, r io.Reader) (string, error) {
	s.uploadsMux.RLock()
	upload, exists := s.uploads[uploadID]
	s.uploadsMux.RUnlock()
	if !exists {
		return "", fmt.Errorf("upload not found")
	}

	partDir := filepath.Join(s.dataDir, ".multipart", uploadID)
	os.MkdirAll(partDir, 0755)
	partPath := filepath.Join(partDir, fmt.Sprintf("part-%d", partNumber))

	hash := md5.New()
	f, err := os.Create(partPath)
	if err != nil {
		return "", err
	}
	writer := io.MultiWriter(f, hash)
	size, err := io.Copy(writer, r)
	f.Close()
	if err != nil {
		os.Remove(partPath)
		return "", err
	}

	etag := hex.EncodeToString(hash.Sum(nil))
	s.uploadsMux.Lock()
	upload.Parts[partNumber] = PartInfo{
		PartNumber: partNumber,
		ETag:       etag,
		Size:       size,
	}
	s.uploadsMux.Unlock()

	return etag, nil
}

func (s *Server) completeMultipartUpload(uploadID string, parts []PartInfo) (string, error) {
	s.uploadsMux.Lock()
	upload, exists := s.uploads[uploadID]
	if !exists {
		s.uploadsMux.Unlock()
		return "", fmt.Errorf("upload not found")
	}
	delete(s.uploads, uploadID)
	s.uploadsMux.Unlock()

	key := upload.Bucket + "/" + upload.Object
	s.lockObject(key)
	defer s.unlockObject(key)

	partDir := filepath.Join(s.dataDir, ".multipart", uploadID)
	defer os.RemoveAll(partDir)

	objPath := s.getObjectPath(upload.Bucket, upload.Object)
	metaPath := s.getMetaPath(upload.Bucket, upload.Object)
	tempMetaPath := metaPath + ".tmp"
	os.MkdirAll(filepath.Dir(objPath), 0755)

	tempPath := objPath + ".tmp"
	f, err := os.Create(tempPath)
	if err != nil {
		return "", err
	}

	hash := md5.New()
	writer := io.MultiWriter(f, hash)
	var totalSize int64

	sort.Slice(parts, func(i, j int) bool {
		return parts[i].PartNumber < parts[j].PartNumber
	})

	for _, part := range parts {
		partPath := filepath.Join(partDir, fmt.Sprintf("part-%d", part.PartNumber))
		partFile, err := os.Open(partPath)
		if err != nil {
			f.Close()
			os.Remove(tempPath)
			return "", err
		}
		size, err := io.Copy(writer, partFile)
		partFile.Close()
		if err != nil {
			f.Close()
			os.Remove(tempPath)
			return "", err
		}
		totalSize += size
	}
	f.Close()

	etag := hex.EncodeToString(hash.Sum(nil))

	meta := &ObjectMeta{
		Size:        totalSize,
		ContentType: "application/octet-stream",
		MD5:         etag,
		UploadTime:  time.Now(),
		Metadata:    make(map[string]string),
	}
	metaData, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		os.Remove(tempPath)
		return "", err
	}
	if err := os.WriteFile(tempMetaPath, metaData, 0644); err != nil {
		os.Remove(tempPath)
		return "", err
	}

	if err := os.Rename(tempMetaPath, metaPath); err != nil {
		os.Remove(tempPath)
		os.Remove(tempMetaPath)
		return "", err
	}

	if err := os.Rename(tempPath, objPath); err != nil {
		os.Remove(tempPath)
		os.Remove(metaPath)
		return "", err
	}

	return etag, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(r.URL.Path, "/")
	parts := strings.SplitN(path, "/", 2)

	if path == "" {
		if r.Method == "GET" {
			buckets, err := s.listBuckets()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{"buckets": buckets})
			return
		}
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	bucket := parts[0]
	var object string
	if len(parts) > 1 {
		object = parts[1]
	}

	if r.URL.Query().Get("uploads") != "" {
		if r.Method == "POST" {
			uploadID, err := s.initMultipartUpload(bucket, object, r.Header.Get("Content-Type"), extractMetadata(r.Header))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"uploadId": uploadID})
			return
		}
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if uploadID := r.URL.Query().Get("uploadId"); uploadID != "" {
		if r.Method == "PUT" {
			partNumber, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
			etag, err := s.uploadPart(uploadID, partNumber, r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("ETag", `"`+etag+`"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == "POST" {
			var req struct {
				Parts []PartInfo `json:"parts"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			etag, err := s.completeMultipartUpload(uploadID, req.Parts)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"etag": etag})
			return
		}
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if object == "" {
		if r.Method == "PUT" {
			if err := s.createBucket(bucket); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == "DELETE" {
			if err := s.deleteBucket(bucket); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == "GET" {
			prefix := r.URL.Query().Get("prefix")
			marker := r.URL.Query().Get("marker")
			maxKeys, _ := strconv.Atoi(r.URL.Query().Get("max-keys"))
			if maxKeys <= 0 {
				maxKeys = 1000
			}
			objects, isTruncated, err := s.listObjects(bucket, prefix, marker, maxKeys)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"objects":     objects,
				"isTruncated": isTruncated,
			})
			return
		}
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	switch r.Method {
	case "PUT":
		contentMD5 := r.Header.Get("Content-MD5")
		contentType := r.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		etag, err := s.putObject(bucket, object, r.Body, contentMD5, contentType, extractMetadata(r.Header))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(http.StatusOK)

	case "GET":
		if err := s.getObject(bucket, object, w, r.Header.Get("Range")); err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
		}

	case "HEAD":
		if err := s.headObject(bucket, object, w); err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
		}

	case "DELETE":
		if err := s.deleteObject(bucket, object); err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func extractMetadata(headers http.Header) map[string]string {
	meta := make(map[string]string)
	for k, v := range headers {
		if strings.HasPrefix(k, "X-Amz-Meta-") {
			key := strings.TrimPrefix(k, "X-Amz-Meta-")
			if len(v) > 0 {
				meta[key] = v[0]
			}
		}
	}
	return meta
}

func main() {
	dataDir := flag.String("data", "./storage", "Data directory")
	port := flag.Int("port", 9000, "Port to listen on")
	flag.Parse()

	os.MkdirAll(*dataDir, 0755)
	server := NewServer(*dataDir)

	fmt.Printf("Server starting on port %d, data directory: %s\n", *port, *dataDir)
	http.ListenAndServe(fmt.Sprintf(":%d", *port), server)
}

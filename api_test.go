package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func setupTestServer(t *testing.T) *httptest.Server {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	lim := NewLimiter(0)
	srv := &Server{store: store, limiter: lim, host: "127.0.0.1", port: "8099"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", srv.handleInfo)
	mux.HandleFunc("POST /api/upload/start", srv.handleStart)
	mux.HandleFunc("POST /api/upload/chunk/{sid}/{idx}", srv.handleChunk)
	mux.HandleFunc("GET /api/download", srv.handleDownload)
	mux.HandleFunc("DELETE /api/files", srv.handleDelete)
	mux.HandleFunc("POST /api/settings", srv.handleSettings)
	return httptest.NewServer(mux)
}

func postStart(t *testing.T, base string, req map[string]any) (string, []int) {
	b, _ := json.Marshal(req)
	resp, err := http.Post(base+"/api/upload/start", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Sid      string `json:"sid"`
		Received []int  `json:"received"`
		Error    string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.Error != "" {
		t.Fatal("start 失败: " + out.Error)
	}
	return out.Sid, out.Received
}

func postChunk(t *testing.T, base, sid string, idx int, data []byte) {
	resp, err := http.Post(base+"/api/upload/chunk/"+sid+"/"+strconv.Itoa(idx),
		"application/octet-stream", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Error string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.Error != "" {
		t.Fatal("分片失败: " + out.Error)
	}
}

func makeFile(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((int(i)*31 + int(seed)) % 256)
	}
	return b
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return string(s[:])
}

func getInfo(t *testing.T, base string) []*FileEntry {
	resp, err := http.Get(base + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Files []*FileEntry `json:"files"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	return out.Files
}

func download(t *testing.T, base, id string) []byte {
	resp, err := http.Get(base + "/api/download?id=" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return b
}

func TestFullUploadAndDownload(t *testing.T) {
	srv := setupTestServer(t)
	defer srv.Close()
	base := srv.URL

	const size = 1228800
	const chunk = 256 * 1024
	data := makeFile(size, 7)
	chunks := (size + chunk - 1) / chunk

	sid, _ := postStart(t, base, map[string]any{
		"fileKey": "f1", "groupKey": "f1", "name": "demo.bin",
		"relPath": "", "size": size, "chunks": chunks,
	})
	for i := 0; i < chunks; i++ {
		s := i * chunk
		e := s + chunk
		if e > size {
			e = size
		}
		postChunk(t, base, sid, i, data[s:e])
	}

	files := getInfo(t, base)
	if len(files) != 1 {
		t.Fatalf("期望 1 个条目，实际 %d", len(files))
	}
	dl := download(t, base, files[0].ID)
	if sha(dl) != sha(data) {
		t.Fatal("下载文件与源文件不一致")
	}
}

func TestResumeTransfer(t *testing.T) {
	srv := setupTestServer(t)
	defer srv.Close()
	base := srv.URL

	const size = 768 * 1024
	const chunk = 256 * 1024
	data := makeFile(size, 13)
	chunks := (size + chunk - 1) / chunk

	req := map[string]any{
		"fileKey": "f2", "groupKey": "f2", "name": "resume.bin",
		"relPath": "", "size": size, "chunks": chunks,
	}
	sid, _ := postStart(t, base, req)
	// 只传前两片
	for i := 0; i < 2; i++ {
		s := i * chunk
		e := s + chunk
		if e > size {
			e = size
		}
		postChunk(t, base, sid, i, data[s:e])
	}

	// 模拟断线重连：重新发起，应复用会话并返回已接收分片
	sid2, received := postStart(t, base, req)
	if sid2 != sid || len(received) != 2 || received[0] != 0 || received[1] != 1 {
		t.Fatalf("续传状态不正确: sid=%s received=%v", sid2, received)
	}
	for i := 2; i < chunks; i++ {
		s := i * chunk
		e := s + chunk
		if e > size {
			e = size
		}
		postChunk(t, base, sid2, i, data[s:e])
	}

	files := getInfo(t, base)
	if len(files) != 1 {
		t.Fatalf("期望 1 个条目，实际 %d", len(files))
	}
	dl := download(t, base, files[0].ID)
	if sha(dl) != sha(data) {
		t.Fatal("续传后文件不一致")
	}
}

func TestFolderPackZip(t *testing.T) {
	srv := setupTestServer(t)
	defer srv.Close()
	base := srv.URL

	sidA, _ := postStart(t, base, map[string]any{
		"fileKey": "fa", "groupKey": "photos", "name": "a.jpg",
		"relPath": "photos/a.jpg", "size": 1024, "chunks": 1,
	})
	postChunk(t, base, sidA, 0, makeFile(1024, 1))

	sidB, _ := postStart(t, base, map[string]any{
		"fileKey": "fb", "groupKey": "photos", "name": "b.png",
		"relPath": "photos/sub/b.png", "size": 2048, "chunks": 1,
	})
	postChunk(t, base, sidB, 0, makeFile(2048, 2))

	var folder *FileEntry
	for _, f := range getInfo(t, base) {
		if f.IsFolder && f.Name == "photos" {
			folder = f
		}
	}
	if folder == nil {
		t.Fatal("未找到文件夹条目")
	}
	if len(folder.Paths) != 2 {
		t.Fatalf("期望 2 个文件，实际 %d", len(folder.Paths))
	}

	zipData := download(t, base, folder.ID)
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, zf := range zr.File {
		names[zf.Name] = true
	}
	if !names["photos/a.jpg"] || !names["photos/sub/b.png"] {
		t.Fatalf("zip 内容缺失: %v", names)
	}
}

func TestSettingsLimit(t *testing.T) {
	srv := setupTestServer(t)
	defer srv.Close()
	base := srv.URL

	b, _ := json.Marshal(map[string]any{"limitKBps": 512})
	resp, err := http.Post(base+"/api/settings", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		LimitKBps int64 `json:"limitKBps"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.LimitKBps != 512 {
		t.Fatalf("限速设置未生效: %d", out.LimitKBps)
	}
}

func TestDeleteEntry(t *testing.T) {
	srv := setupTestServer(t)
	defer srv.Close()
	base := srv.URL

	data := makeFile(512, 3)
	sid, _ := postStart(t, base, map[string]any{
		"fileKey": "fd", "groupKey": "fd", "name": "del.bin",
		"relPath": "", "size": 512, "chunks": 1,
	})
	postChunk(t, base, sid, 0, data)
	files := getInfo(t, base)
	if len(files) != 1 {
		t.Fatal("上传后应有 1 个条目")
	}
	req, _ := http.NewRequest("DELETE", base+"/api/files?id="+files[0].ID, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(getInfo(t, base)) != 0 {
		t.Fatal("删除后条目应为空")
	}
}

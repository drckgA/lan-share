package main

import (
	"archive/zip"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Server struct {
	store    *Store
	limiter  *Limiter
	host     string
	port     string
	limitKB  int64
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{
		"host":      s.host,
		"port":      s.port,
		"files":     s.store.ListEntries(),
		"limitKBps": s.limitKB,
	})
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	var req startReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "请求体解析失败: " + err.Error()})
		return
	}
	if req.FileKey == "" || req.Size < 0 {
		writeJSON(w, 400, map[string]string{"error": "参数不合法"})
		return
	}
	sess, received, err := s.store.StartSession(req)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"sid": sess.ID, "received": received})
}

func (s *Server) handleChunk(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "分片下标不合法"})
		return
	}
	sess, ok := s.store.getSession(sid)
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "会话不存在，需重新发起上传"})
		return
	}
	throttled := &throttleReader{r: r.Body, l: s.limiter}
	if err := s.store.SaveChunk(sess, idx, throttled); err != nil {
		writeJSON(w, 500, map[string]string{"error": "分片写入失败: " + err.Error()})
		return
	}
	if s.store.MarkReceived(sess, idx) {
		if _, err := s.store.Finalize(sess); err != nil {
			writeJSON(w, 500, map[string]string{"error": "拼装失败: " + err.Error()})
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "idx": idx})
}

func (s *Server) handleFiles(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.store.ListEntries())
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeJSON(w, 400, map[string]string{"error": "缺少 id"})
		return
	}
	if err := s.store.DeleteEntry(id); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LimitKBps int64 `json:"limitKBps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "请求体解析失败"})
		return
	}
	if req.LimitKBps < 0 {
		req.LimitKBps = 0
	}
	s.limitKB = req.LimitKBps
	s.limiter.Set(req.LimitKBps * 1024)
	writeJSON(w, 200, map[string]any{"limitKBps": s.limitKB})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	e := s.store.EntryByID(id)
	if e == nil {
		http.NotFound(w, r)
		return
	}
	base := filepath.Join(s.store.dir, "received", e.ID)
	disp := func(name string) string {
		esc := url.PathEscape(name)
		return "attachment; filename=\"" + esc + \"; filename*=UTF-8''" + esc
	}

	if e.IsFolder {
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", disp(e.Name + ".zip"))
		zw := zip.NewWriter(w)
		defer zw.Close()
		_ = filepath.Walk(base, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(base, path)
			rel = filepath.ToSlash(rel)
			rel = strings.TrimPrefix(rel, e.Name+"/")
			arcName := e.Name + "/" + rel
			hdr, _ := zip.FileInfoHeader(info)
			hdr.Name = arcName
			fw, err := zw.CreateHeader(hdr)
			if err != nil {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return nil
			}
			defer f.Close()
			_, _ = limitedCopy(fw, f, s.limiter)
			return nil
		})
		return
	}

	path := filepath.Join(base, filepath.FromSlash(e.RelPath))
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, _ := f.Stat()
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.Header().Set("Content-Disposition", disp(e.Name))
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = limitedCopy(w, f, s.limiter)
}

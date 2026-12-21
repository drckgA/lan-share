package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FileEntry 已落盘的文件 / 文件夹条目，返回给前端展示。
type FileEntry struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	RelPath   string    `json:"relPath"`
	Size      int64     `json:"size"`
	IsFolder  bool      `json:"isFolder"`
	GroupKey  string    `json:"groupKey"`
	Paths     []string  `json:"paths"`
	SizeSum   int64     `json:"sizeSum"`
	CreatedAt time.Time `json:"createdAt"`
}

// session 一次分片上传会话，支持中断后续传。
type session struct {
	ID        string       `json:"id"`
	FileKey   string       `json:"fileKey"`
	GroupKey  string       `json:"groupKey"`
	Name      string       `json:"name"`
	RelPath   string       `json:"relPath"`
	Size      int64        `json:"size"`
	Chunks    int          `json:"chunks"`
	Received  map[int]bool `json:"received"`
	Final     bool         `json:"final"`
	CreatedAt time.Time    `json:"createdAt"`
}

type manifest struct {
	Sessions map[string]*session   `json:"sessions"`
	Entries  map[string]*FileEntry `json:"entries"`
}

// startReq 前端发起分片上传时的请求体。
type startReq struct {
	FileKey  string `json:"fileKey"`
	GroupKey string `json:"groupKey"`
	Name     string `json:"name"`
	RelPath  string `json:"relPath"`
	Size     int64  `json:"size"`
	Chunks   int    `json:"chunks"`
}

var errTraversal = errors.New("非法路径")

func randID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// safeRel 清洗相对路径，拦截 ../ 等穿越写法。
func safeRel(p string) (string, error) {
	p = filepath.ToSlash(strings.TrimSpace(p))
	if p == "" {
		return "", nil
	}
	var out []string
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errTraversal
		}
		out = append(out, part)
	}
	return strings.Join(out, "/"), nil
}

// Store 内存注册表 + JSON 持久化，重启后可恢复续传与文件列表。
type Store struct {
	mu       sync.Mutex
	dir      string
	sessions map[string]*session
	entries  map[string]*FileEntry
}

func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "received"), 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir:      dir,
		sessions: map[string]*session{},
		entries:  map[string]*FileEntry{},
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) manifestPath() string { return filepath.Join(s.dir, "manifest.json") }

func (s *Store) load() error {
	b, err := os.ReadFile(s.manifestPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	if m.Sessions != nil {
		s.sessions = m.Sessions
	}
	if m.Entries != nil {
		s.entries = m.Entries
	}
	return nil
}

func (s *Store) save() {
	m := manifest{Sessions: s.sessions, Entries: s.entries}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	tmp := s.manifestPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, s.manifestPath())
	}
}

// StartSession 命中未完成的旧会话则直接复用（断点续传），否则新建会话。
// 返回会话 ID 与已收到的分片下标列表。
func (s *Store) StartSession(req startReq) (*session, []int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, sess := range s.sessions {
		if sess.FileKey == req.FileKey && !sess.Final {
			received := make([]int, 0, len(sess.Received))
			for i := range sess.Received {
				received = append(received, i)
			}
			sort.Ints(received)
			return sess, received, nil
		}
	}

	rel, err := safeRel(req.RelPath)
	if err != nil {
		return nil, nil, err
	}
	sess := &session{
		ID:        randID(),
		FileKey:   req.FileKey,
		GroupKey:  req.GroupKey,
		Name:      req.Name,
		RelPath:   rel,
		Size:      req.Size,
		Chunks:    req.Chunks,
		Received:  map[int]bool{},
		CreatedAt: time.Now(),
	}
	if sess.Chunks <= 0 {
		sess.Chunks = 1
	}
	s.sessions[sess.ID] = sess
	_ = os.MkdirAll(filepath.Join(s.dir, "sessions", sess.ID, "chunks"), 0o755)
	s.save()
	return sess, []int{}, nil
}

func (s *Store) getSession(id string) (*session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	return sess, ok
}

// SaveChunk 落盘一个分片。
func (s *Store) SaveChunk(sess *session, idx int, r io.Reader) error {
	chunkDir := filepath.Join(s.dir, "sessions", sess.ID, "chunks")
	if err := os.MkdirAll(chunkDir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(chunkDir, strconv.Itoa(idx)+".tmp")
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	f.Close()
	return os.Rename(tmp, filepath.Join(chunkDir, strconv.Itoa(idx)))
}

// MarkReceived 记录分片并判断是否全部到齐。
func (s *Store) MarkReceived(sess *session, idx int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess.Received[idx] = true
	if len(sess.Received) >= sess.Chunks {
		return true
	}
	return false
}

// Assemble 把分片拼装成最终文件，清理分片目录。
func (s *Store) Assemble(sess *session, dest string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return 0, err
	}
	out, err := os.Create(dest)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	chunkDir := filepath.Join(s.dir, "sessions", sess.ID, "chunks")
	for i := 0; i < sess.Chunks; i++ {
		cf, err := os.Open(filepath.Join(chunkDir, strconv.Itoa(i)))
		if err != nil {
			return 0, fmt.Errorf("分片 %d 缺失: %w", i, err)
		}
		if _, err := io.Copy(out, cf); err != nil {
			cf.Close()
			return 0, err
		}
		cf.Close()
	}
	fi, _ := out.Stat()
	if fi.Size() != sess.Size {
		return 0, fmt.Errorf("文件大小不一致: 期望 %d 实际 %d", sess.Size, fi.Size())
	}
	_ = os.RemoveAll(filepath.Join(s.dir, "sessions", sess.ID))
	return fi.Size(), nil
}

// Finalize 会话到齐后拼装文件并登记条目（文件夹上传归并到同一文件夹条目）。
func (s *Store) Finalize(sess *session) (*FileEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var entry *FileEntry
	if sess.RelPath == "" {
		// 单文件
		dest := filepath.Join(s.dir, "received", sess.ID, sess.Name)
		if _, err := s.Assemble(sess, dest); err != nil {
			return nil, err
		}
		entry = &FileEntry{
			ID:        sess.ID,
			Name:      sess.Name,
			RelPath:   sess.Name,
			Size:      sess.Size,
			IsFolder:  false,
			GroupKey:  sess.GroupKey,
			Paths:     []string{sess.Name},
			SizeSum:   sess.Size,
			CreatedAt: time.Now(),
		}
		s.entries[entry.ID] = entry
	} else {
		// 文件夹内的文件：归入 groupKey 对应的文件夹条目
		var folder *FileEntry
		for _, e := range s.entries {
			if e.IsFolder && e.GroupKey == sess.GroupKey {
				folder = e
				break
			}
		}
		if folder == nil {
			folder = &FileEntry{
				ID:        randID(),
				Name:      sess.GroupKey,
				IsFolder:  true,
				GroupKey:  sess.GroupKey,
				Paths:     []string{},
				CreatedAt: time.Now(),
			}
			s.entries[folder.ID] = folder
		}
		dest := filepath.Join(s.dir, "received", folder.ID, filepath.FromSlash(sess.RelPath))
		if _, err := s.Assemble(sess, dest); err != nil {
			return nil, err
		}
		folder.Paths = append(folder.Paths, sess.RelPath)
		folder.SizeSum += sess.Size
		entry = folder
	}

	sess.Final = true
	delete(s.sessions, sess.ID)
	s.save()
	return entry, nil
}

func (s *Store) ListEntries() []*FileEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*FileEntry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (s *Store) EntryByID(id string) *FileEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[id]
}

// DeleteEntry 删除条目及其所属会话；文件夹条目会连同内部文件一起删除。
func (s *Store) DeleteEntry(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return nil
	}
	_ = os.RemoveAll(filepath.Join(s.dir, "received", e.ID))
	for sid, sess := range s.sessions {
		if sess.FileKey == id || (e.IsFolder && sess.GroupKey == e.GroupKey) {
			_ = os.RemoveAll(filepath.Join(s.dir, "sessions", sid))
			delete(s.sessions, sid)
		}
	}
	delete(s.entries, id)
	s.save()
	return nil
}

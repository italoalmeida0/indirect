package apps

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
)

const (
	dbSnapshotVersion  = 1
	dbCompactThreshold = 200
)

// KVItem is one key-value pair returned by AppDB.List.
type KVItem struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

// SearchHit is one document match returned by AppDB.SearchScored.
type SearchHit struct {
	Doc   map[string]any `json:"doc"`
	Score float64        `json:"score"`
}

// BatchOp describes one operation inside an atomic AppDB.Batch transaction.
type BatchOp struct {
	Op         string         `json:"op"` // "kv.set" | "kv.del" | "col.put" | "col.insert" | "col.update" | "col.remove" | "cache.set" | "cache.del"
	Key        string         `json:"key,omitempty"`
	Collection string         `json:"collection,omitempty"`
	ID         string         `json:"id,omitempty"`
	Value      any            `json:"value,omitempty"`
	Doc        map[string]any `json:"doc,omitempty"`
	Patch      map[string]any `json:"patch,omitempty"`
	TTLSec     int            `json:"ttlSec,omitempty"`
}

type dbCacheEntry struct {
	Value     any   `json:"value"`
	ExpiresAt int64 `json:"expiresAt,omitempty"` // UnixMilli; 0 means no expiry
}

type dbSnapshot struct {
	Version     int                                  `json:"version"`
	Seq         uint64                               `json:"seq,omitempty"`
	KV          map[string]any                       `json:"kv"`
	Collections map[string]map[string]map[string]any `json:"collections"`
	Cache       map[string]dbCacheEntry              `json:"cache"`
}

type dbWALEntry struct {
	Seq        uint64         `json:"seq,omitempty"`
	Op         string         `json:"op"`
	Key        string         `json:"key,omitempty"`
	Collection string         `json:"collection,omitempty"`
	ID         string         `json:"id,omitempty"`
	Value      any            `json:"value,omitempty"`
	Doc        map[string]any `json:"doc,omitempty"`
	ExpiresAt  int64          `json:"expiresAt,omitempty"`
	Batch      []dbWALEntry   `json:"batch,omitempty"`
}

// AppDB is a pure-Go, crash-safe, transactional local JSON + WAL database for a
// single Personal App, stored at <dataDir>/db.json and <dataDir>/db.wal.jsonl.
type AppDB struct {
	mu               sync.RWMutex
	dataDir          string
	snapshotPath     string
	walPath          string
	walFile          *os.File
	walOps           int
	seq              uint64
	snapSeq          uint64
	compactThreshold int
	closed           bool
	now              func() time.Time

	kv          map[string]any
	collections map[string]map[string]map[string]any
	cache       map[string]dbCacheEntry
}

// OpenAppDB opens (or creates) an AppDB inside dataDir, loading db.json and
// replaying any pending records from db.wal.jsonl.
func OpenAppDB(dataDir string) (*AppDB, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("dataDir is required")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create app db dir: %w", err)
	}

	db := &AppDB{
		dataDir:          dataDir,
		snapshotPath:     filepath.Join(dataDir, "db.json"),
		walPath:          filepath.Join(dataDir, "db.wal.jsonl"),
		compactThreshold: dbCompactThreshold,
		now:              time.Now,
		kv:               make(map[string]any),
		collections:      make(map[string]map[string]map[string]any),
		cache:            make(map[string]dbCacheEntry),
	}

	if err := db.loadSnapshotLocked(); err != nil {
		return nil, err
	}
	truncatedTail, err := db.replayWALLocked()
	if err != nil {
		return nil, err
	}
	if truncatedTail || db.walOps >= db.compactThreshold {
		if err := db.compactLocked(); err != nil {
			return nil, err
		}
	}
	if err := db.openWALFileLocked(); err != nil {
		return nil, err
	}
	return db, nil
}

func (db *AppDB) loadSnapshotLocked() error {
	raw, err := os.ReadFile(db.snapshotPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read db.json: %w", err)
	}
	if len(bytesTrimSpace(raw)) == 0 {
		return nil
	}
	var snap dbSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("parse db.json: %w", err)
	}
	db.snapSeq = snap.Seq
	db.seq = snap.Seq
	if snap.KV != nil {
		db.kv = snap.KV
	}
	if snap.Collections != nil {
		db.collections = snap.Collections
	}
	if snap.Cache != nil {
		db.cache = snap.Cache
	}
	return nil
}

func (db *AppDB) replayWALLocked() (bool, error) {
	f, err := os.Open(db.walPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("open db.wal.jsonl: %w", err)
	}
	defer f.Close()

	reader := bufio.NewReader(f)
	truncatedTail := false
	for {
		line, rerr := reader.ReadBytes('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return false, fmt.Errorf("read db.wal.jsonl: %w", rerr)
		}
		trimmed := bytesTrimSpace(line)
		if len(trimmed) > 0 {
			var entry dbWALEntry
			if uerr := json.Unmarshal(trimmed, &entry); uerr != nil {
				if errors.Is(rerr, io.EOF) {
					// Tolerate a partial trailing line left by an abrupt crash.
					truncatedTail = true
					break
				}
				return false, fmt.Errorf("corrupt WAL record: %w", uerr)
			}
			// Skip entries already reflected in the durable snapshot (crash
			// between snapshot write and WAL truncation).
			if entry.Seq > 0 && entry.Seq <= db.snapSeq {
				if errors.Is(rerr, io.EOF) {
					break
				}
				continue
			}
			db.applyWALEntryLocked(entry)
			if entry.Seq > db.seq {
				db.seq = entry.Seq
			}
			db.walOps++
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
	}
	return truncatedTail, nil
}

func (db *AppDB) openWALFileLocked() error {
	if db.walFile != nil {
		_ = db.walFile.Close()
		db.walFile = nil
	}
	f, err := os.OpenFile(db.walPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open wal for append: %w", err)
	}
	db.walFile = f
	return nil
}

func (db *AppDB) appendWALLocked(entry dbWALEntry) error {
	if db.closed {
		return errors.New("app db is closed")
	}
	if db.walFile == nil {
		if err := db.openWALFileLocked(); err != nil {
			return err
		}
	}
	nextSeq := db.seq + 1
	entry.Seq = nextSeq
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	var preSize int64
	if fi, serr := db.walFile.Stat(); serr == nil {
		preSize = fi.Size()
	}
	rollbackWAL := func() {
		_ = db.walFile.Truncate(preSize)
		_, _ = db.walFile.Seek(preSize, io.SeekStart)
	}

	n, err := db.walFile.Write(b)
	if err != nil || n != len(b) {
		rollbackWAL()
		if err == nil {
			err = io.ErrShortWrite
		}
		return fmt.Errorf("write wal: %w", err)
	}
	if err := db.walFile.Sync(); err != nil {
		rollbackWAL()
		return fmt.Errorf("sync wal: %w", err)
	}
	db.seq = nextSeq
	db.walOps++
	return nil
}

func (db *AppDB) maybeCompactLocked() error {
	if db.compactThreshold > 0 && db.walOps >= db.compactThreshold {
		return db.compactLocked()
	}
	return nil
}

func (db *AppDB) compactLocked() error {
	nowMs := db.now().UnixMilli()
	for k, e := range db.cache {
		if e.ExpiresAt > 0 && nowMs >= e.ExpiresAt {
			delete(db.cache, k)
		}
	}
	return db.persistSnapshotLocked(db.kv, db.collections, db.cache, db.seq)
}

func (db *AppDB) persistSnapshotLocked(
	kv map[string]any,
	cols map[string]map[string]map[string]any,
	cache map[string]dbCacheEntry,
	seq uint64,
) error {
	snap := dbSnapshot{
		Version:     dbSnapshotVersion,
		Seq:         seq,
		KV:          kv,
		Collections: cols,
		Cache:       cache,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("marshal db snapshot: %w", err)
	}
	if err := durable.Write(db.snapshotPath, raw); err != nil {
		return fmt.Errorf("write db snapshot: %w", err)
	}
	db.snapSeq = seq
	if db.walFile != nil {
		_ = db.walFile.Close()
		db.walFile = nil
	}
	if err := durable.Write(db.walPath, nil); err != nil {
		return fmt.Errorf("truncate wal: %w", err)
	}
	db.walOps = 0
	if !db.closed {
		return db.openWALFileLocked()
	}
	return nil
}

// Compact flushes the in-memory state atomically to db.json and truncates db.wal.jsonl.
func (db *AppDB) Compact() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return errors.New("app db is closed")
	}
	return db.compactLocked()
}

// WALOps returns the number of uncompacted WAL mutations currently buffered.
func (db *AppDB) WALOps() int {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.walOps
}

// Close compacts any pending WAL mutations into db.json and closes file handles.
func (db *AppDB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return nil
	}
	var firstErr error
	if db.walOps > 0 {
		if err := db.compactLocked(); err != nil {
			firstErr = err
		}
	}
	db.closed = true
	if db.walFile != nil {
		if err := db.walFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		db.walFile = nil
	}
	return firstErr
}

func (db *AppDB) applyWALEntryLocked(e dbWALEntry) {
	switch e.Op {
	case "kv.set":
		db.kv[e.Key] = e.Value
	case "kv.del":
		delete(db.kv, e.Key)
	case "col.put":
		col := normalizeColName(e.Collection)
		c := db.collections[col]
		if c == nil {
			c = make(map[string]map[string]any)
			db.collections[col] = c
		}
		doc := cloneDoc(e.Doc)
		doc["id"] = e.ID
		c[e.ID] = doc
	case "col.remove":
		col := normalizeColName(e.Collection)
		if c := db.collections[col]; c != nil {
			delete(c, e.ID)
			if len(c) == 0 {
				delete(db.collections, col)
			}
		}
	case "cache.set":
		db.cache[e.Key] = dbCacheEntry{Value: e.Value, ExpiresAt: e.ExpiresAt}
	case "cache.del":
		delete(db.cache, e.Key)
	case "batch":
		for _, sub := range e.Batch {
			db.applyWALEntryLocked(sub)
		}
	}
}

func normalizeColName(col string) string {
	col = strings.TrimSpace(col)
	col = strings.TrimPrefix(col, "collection:")
	return col
}

// ---- KV operations ----

func (db *AppDB) Get(key string) (any, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	v, ok := db.kv[key]
	if !ok {
		return nil, false
	}
	return cloneAny(v), true
}

func (db *AppDB) Set(key string, val any) error {
	if key == "" {
		return errors.New("key is required")
	}
	norm, err := normalizeJSONValue(val)
	if err != nil {
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	entry := dbWALEntry{Op: "kv.set", Key: key, Value: norm}
	if err := db.appendWALLocked(entry); err != nil {
		return err
	}
	db.applyWALEntryLocked(entry)
	return db.maybeCompactLocked()
}

func (db *AppDB) Del(key string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, exists := db.kv[key]; !exists {
		return nil
	}
	entry := dbWALEntry{Op: "kv.del", Key: key}
	if err := db.appendWALLocked(entry); err != nil {
		return err
	}
	db.applyWALEntryLocked(entry)
	return db.maybeCompactLocked()
}

func (db *AppDB) List(prefix string, limit int) []KVItem {
	db.mu.RLock()
	defer db.mu.RUnlock()
	keys := make([]string, 0, len(db.kv))
	for k := range db.kv {
		if prefix == "" || strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]KVItem, 0, len(keys))
	for _, k := range keys {
		out = append(out, KVItem{Key: k, Value: cloneAny(db.kv[k])})
	}
	return out
}

// ---- Collection handle helper ----

// AppCollection is a scoped view over one named collection in AppDB.
type AppCollection struct {
	db   *AppDB
	name string
}

// Collection returns a scoped collection handle.
func (db *AppDB) Collection(name string) *AppCollection {
	return &AppCollection{db: db, name: normalizeColName(name)}
}

func (c *AppCollection) Put(id string, doc map[string]any) (map[string]any, error) {
	return c.db.Put(c.name, id, doc)
}
func (c *AppCollection) Get(id string) (map[string]any, bool) {
	return c.db.GetDoc(c.name, id)
}
func (c *AppCollection) Insert(doc map[string]any) (map[string]any, error) {
	return c.db.Insert(c.name, doc)
}
func (c *AppCollection) Update(id string, patch map[string]any) (map[string]any, error) {
	return c.db.Update(c.name, id, patch)
}
func (c *AppCollection) Remove(id string) (bool, error) {
	return c.db.Remove(c.name, id)
}
func (c *AppCollection) Find(filter map[string]any, sortField string, sortDesc bool, limit, offset int) ([]map[string]any, error) {
	return c.db.Find(c.name, filter, sortField, sortDesc, limit, offset)
}
func (c *AppCollection) Count(filter map[string]any) int {
	return c.db.Count(c.name, filter)
}
func (c *AppCollection) Search(query string, fields []string, limit int) []map[string]any {
	return c.db.Search(c.name, query, fields, limit)
}

// ---- Collection operations ----

func (db *AppDB) Put(col, id string, doc map[string]any) (map[string]any, error) {
	col = normalizeColName(col)
	if col == "" {
		return nil, errors.New("collection name is required")
	}
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("document id is required")
	}
	norm, err := normalizeJSONDoc(doc)
	if err != nil {
		return nil, err
	}
	norm["id"] = id

	db.mu.Lock()
	defer db.mu.Unlock()
	entry := dbWALEntry{Op: "col.put", Collection: col, ID: id, Doc: norm}
	if err := db.appendWALLocked(entry); err != nil {
		return nil, err
	}
	db.applyWALEntryLocked(entry)
	if err := db.maybeCompactLocked(); err != nil {
		return nil, err
	}
	return cloneDoc(norm), nil
}

func (db *AppDB) GetDoc(col, id string) (map[string]any, bool) {
	col = normalizeColName(col)
	db.mu.RLock()
	defer db.mu.RUnlock()
	c := db.collections[col]
	if c == nil {
		return nil, false
	}
	doc, ok := c[id]
	if !ok {
		return nil, false
	}
	return cloneDoc(doc), true
}

func (db *AppDB) Insert(col string, doc map[string]any) (map[string]any, error) {
	col = normalizeColName(col)
	if col == "" {
		return nil, errors.New("collection name is required")
	}
	norm, err := normalizeJSONDoc(doc)
	if err != nil {
		return nil, err
	}
	id, _ := norm["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		id = generateDocID()
	}
	norm["id"] = id

	db.mu.Lock()
	defer db.mu.Unlock()
	if c := db.collections[col]; c != nil {
		if _, exists := c[id]; exists {
			return nil, fmt.Errorf("document %q already exists in collection %q", id, col)
		}
	}
	entry := dbWALEntry{Op: "col.put", Collection: col, ID: id, Doc: norm}
	if err := db.appendWALLocked(entry); err != nil {
		return nil, err
	}
	db.applyWALEntryLocked(entry)
	if err := db.maybeCompactLocked(); err != nil {
		return nil, err
	}
	return cloneDoc(norm), nil
}

func (db *AppDB) Update(col, id string, patch map[string]any) (map[string]any, error) {
	col = normalizeColName(col)
	if col == "" {
		return nil, errors.New("collection name is required")
	}
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("document id is required")
	}
	normPatch, err := normalizeJSONDoc(patch)
	if err != nil {
		return nil, err
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	c := db.collections[col]
	if c == nil {
		return nil, os.ErrNotExist
	}
	existing, ok := c[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	merged := cloneDoc(existing)
	for k, v := range normPatch {
		if k == "id" {
			continue
		}
		merged[k] = v
	}
	merged["id"] = id

	entry := dbWALEntry{Op: "col.put", Collection: col, ID: id, Doc: merged}
	if err := db.appendWALLocked(entry); err != nil {
		return nil, err
	}
	db.applyWALEntryLocked(entry)
	if err := db.maybeCompactLocked(); err != nil {
		return nil, err
	}
	return cloneDoc(merged), nil
}

func (db *AppDB) Remove(col, id string) (bool, error) {
	col = normalizeColName(col)
	if col == "" {
		return false, errors.New("collection name is required")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	c := db.collections[col]
	if c == nil {
		return false, nil
	}
	if _, ok := c[id]; !ok {
		return false, nil
	}
	entry := dbWALEntry{Op: "col.remove", Collection: col, ID: id}
	if err := db.appendWALLocked(entry); err != nil {
		return false, err
	}
	db.applyWALEntryLocked(entry)
	if err := db.maybeCompactLocked(); err != nil {
		return false, err
	}
	return true, nil
}

func (db *AppDB) Find(col string, filter map[string]any, sortField string, sortDesc bool, limit, offset int) ([]map[string]any, error) {
	col = normalizeColName(col)
	db.mu.RLock()
	defer db.mu.RUnlock()
	c := db.collections[col]
	if len(c) == 0 {
		return []map[string]any{}, nil
	}

	matches := make([]map[string]any, 0, len(c))
	for _, doc := range c {
		if matchesFilter(doc, filter) {
			matches = append(matches, doc)
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if sortField != "" {
			va, okA := lookupFieldPath(matches[i], sortField)
			vb, okB := lookupFieldPath(matches[j], sortField)
			cmp := compareValues(va, okA, vb, okB)
			if cmp != 0 {
				if sortDesc {
					return cmp > 0
				}
				return cmp < 0
			}
		}
		idA, _ := matches[i]["id"].(string)
		idB, _ := matches[j]["id"].(string)
		if sortDesc && sortField == "" {
			return idA > idB
		}
		return idA < idB
	})

	if offset < 0 {
		offset = 0
	}
	if offset >= len(matches) {
		return []map[string]any{}, nil
	}
	matches = matches[offset:]
	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}

	out := make([]map[string]any, len(matches))
	for i, doc := range matches {
		out[i] = cloneDoc(doc)
	}
	return out, nil
}

func (db *AppDB) Count(col string, filter map[string]any) int {
	col = normalizeColName(col)
	db.mu.RLock()
	defer db.mu.RUnlock()
	c := db.collections[col]
	if len(c) == 0 {
		return 0
	}
	if len(filter) == 0 {
		return len(c)
	}
	n := 0
	for _, doc := range c {
		if matchesFilter(doc, filter) {
			n++
		}
	}
	return n
}

// Search performs case-insensitive tokenized, substring, and fuzzy relevance search.
func (db *AppDB) Search(col, query string, fields []string, limit int) []map[string]any {
	hits := db.SearchScored(col, query, fields, limit)
	out := make([]map[string]any, len(hits))
	for i, h := range hits {
		out[i] = h.Doc
	}
	return out
}

// SearchScored returns search hits with relevance scores in descending score order.
func (db *AppDB) SearchScored(col, query string, fields []string, limit int) []SearchHit {
	col = normalizeColName(col)
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return []SearchHit{}
	}
	tokens := tokenizeSearch(q)
	if len(tokens) == 0 {
		return []SearchHit{}
	}
	if limit <= 0 {
		limit = 50
	}

	db.mu.RLock()
	defer db.mu.RUnlock()
	c := db.collections[col]
	if len(c) == 0 {
		return []SearchHit{}
	}

	var hits []SearchHit
	for _, doc := range c {
		texts := extractSearchTexts(doc, fields)
		if len(texts) == 0 {
			continue
		}
		score := scoreDocumentSearch(q, tokens, texts)
		if score > 0 {
			hits = append(hits, SearchHit{Doc: cloneDoc(doc), Score: score})
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		idA, _ := hits[i].Doc["id"].(string)
		idB, _ := hits[j].Doc["id"].(string)
		return idA < idB
	})

	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// Batch applies multiple KV, collection, and cache mutations atomically in one WAL record.
func (db *AppDB) Batch(ops []BatchOp) error {
	if len(ops) == 0 {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	nowMs := db.now().UnixMilli()
	// Stage virtual state for collection updates/inserts within the same batch.
	stagedCols := make(map[string]map[string]map[string]any)
	getStagedCol := func(col string) map[string]map[string]any {
		if sc, ok := stagedCols[col]; ok {
			return sc
		}
		sc := make(map[string]map[string]any)
		for id, doc := range db.collections[col] {
			sc[id] = cloneDoc(doc)
		}
		stagedCols[col] = sc
		return sc
	}

	entries := make([]dbWALEntry, 0, len(ops))
	for idx, op := range ops {
		switch op.Op {
		case "kv.set":
			if op.Key == "" {
				return fmt.Errorf("batch[%d]: key is required", idx)
			}
			v, err := normalizeJSONValue(op.Value)
			if err != nil {
				return fmt.Errorf("batch[%d]: %w", idx, err)
			}
			entries = append(entries, dbWALEntry{Op: "kv.set", Key: op.Key, Value: v})
		case "kv.del":
			if op.Key == "" {
				return fmt.Errorf("batch[%d]: key is required", idx)
			}
			entries = append(entries, dbWALEntry{Op: "kv.del", Key: op.Key})
		case "col.put":
			col := normalizeColName(op.Collection)
			if col == "" || strings.TrimSpace(op.ID) == "" {
				return fmt.Errorf("batch[%d]: collection and id are required", idx)
			}
			doc, err := normalizeJSONDoc(op.Doc)
			if err != nil {
				return fmt.Errorf("batch[%d]: %w", idx, err)
			}
			doc["id"] = op.ID
			getStagedCol(col)[op.ID] = cloneDoc(doc)
			entries = append(entries, dbWALEntry{Op: "col.put", Collection: col, ID: op.ID, Doc: doc})
		case "col.insert":
			col := normalizeColName(op.Collection)
			if col == "" {
				return fmt.Errorf("batch[%d]: collection is required", idx)
			}
			doc, err := normalizeJSONDoc(op.Doc)
			if err != nil {
				return fmt.Errorf("batch[%d]: %w", idx, err)
			}
			id := strings.TrimSpace(op.ID)
			if id == "" {
				if s, ok := doc["id"].(string); ok {
					id = strings.TrimSpace(s)
				}
			}
			if id == "" {
				id = generateDocID()
			}
			sc := getStagedCol(col)
			if _, exists := sc[id]; exists {
				return fmt.Errorf("batch[%d]: document %q already exists in %q", idx, id, col)
			}
			doc["id"] = id
			sc[id] = cloneDoc(doc)
			entries = append(entries, dbWALEntry{Op: "col.put", Collection: col, ID: id, Doc: doc})
		case "col.update":
			col := normalizeColName(op.Collection)
			if col == "" || strings.TrimSpace(op.ID) == "" {
				return fmt.Errorf("batch[%d]: collection and id are required", idx)
			}
			patchSrc := op.Patch
			if patchSrc == nil {
				patchSrc = op.Doc
			}
			patch, err := normalizeJSONDoc(patchSrc)
			if err != nil {
				return fmt.Errorf("batch[%d]: %w", idx, err)
			}
			sc := getStagedCol(col)
			existing, ok := sc[op.ID]
			if !ok {
				return fmt.Errorf("batch[%d]: %w", idx, os.ErrNotExist)
			}
			merged := cloneDoc(existing)
			for k, v := range patch {
				if k == "id" {
					continue
				}
				merged[k] = v
			}
			merged["id"] = op.ID
			sc[op.ID] = cloneDoc(merged)
			entries = append(entries, dbWALEntry{Op: "col.put", Collection: col, ID: op.ID, Doc: merged})
		case "col.remove":
			col := normalizeColName(op.Collection)
			if col == "" || strings.TrimSpace(op.ID) == "" {
				return fmt.Errorf("batch[%d]: collection and id are required", idx)
			}
			delete(getStagedCol(col), op.ID)
			entries = append(entries, dbWALEntry{Op: "col.remove", Collection: col, ID: op.ID})
		case "cache.set":
			if op.Key == "" {
				return fmt.Errorf("batch[%d]: cache key is required", idx)
			}
			v, err := normalizeJSONValue(op.Value)
			if err != nil {
				return fmt.Errorf("batch[%d]: %w", idx, err)
			}
			var exp int64
			if op.TTLSec > 0 {
				exp = nowMs + int64(op.TTLSec)*1000
			}
			entries = append(entries, dbWALEntry{Op: "cache.set", Key: op.Key, Value: v, ExpiresAt: exp})
		case "cache.del":
			if op.Key == "" {
				return fmt.Errorf("batch[%d]: cache key is required", idx)
			}
			entries = append(entries, dbWALEntry{Op: "cache.del", Key: op.Key})
		default:
			return fmt.Errorf("batch[%d]: unknown op %q", idx, op.Op)
		}
	}

	batchEntry := dbWALEntry{Op: "batch", Batch: entries}
	if err := db.appendWALLocked(batchEntry); err != nil {
		return err
	}
	db.applyWALEntryLocked(batchEntry)
	return db.maybeCompactLocked()
}

// ---- TTL Cache ----

func (db *AppDB) CacheGet(key string) (any, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	e, ok := db.cache[key]
	if !ok {
		return nil, false
	}
	if e.ExpiresAt > 0 && db.now().UnixMilli() >= e.ExpiresAt {
		return nil, false
	}
	return cloneAny(e.Value), true
}

func (db *AppDB) CacheSet(key string, val any, ttlSec int) error {
	if key == "" {
		return errors.New("cache key is required")
	}
	norm, err := normalizeJSONValue(val)
	if err != nil {
		return err
	}
	var exp int64
	if ttlSec > 0 {
		exp = db.now().UnixMilli() + int64(ttlSec)*1000
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	entry := dbWALEntry{Op: "cache.set", Key: key, Value: norm, ExpiresAt: exp}
	if err := db.appendWALLocked(entry); err != nil {
		return err
	}
	db.applyWALEntryLocked(entry)
	return db.maybeCompactLocked()
}

func (db *AppDB) CacheDel(key string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := db.cache[key]; !ok {
		return nil
	}
	entry := dbWALEntry{Op: "cache.del", Key: key}
	if err := db.appendWALLocked(entry); err != nil {
		return err
	}
	db.applyWALEntryLocked(entry)
	return db.maybeCompactLocked()
}

// ---- Export / Import ----

func (db *AppDB) ExportJSON() ([]byte, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	nowMs := db.now().UnixMilli()
	activeCache := make(map[string]dbCacheEntry, len(db.cache))
	for k, e := range db.cache {
		if e.ExpiresAt == 0 || nowMs < e.ExpiresAt {
			activeCache[k] = dbCacheEntry{Value: cloneAny(e.Value), ExpiresAt: e.ExpiresAt}
		}
	}
	snap := dbSnapshot{
		Version:     dbSnapshotVersion,
		KV:          db.kv,
		Collections: db.collections,
		Cache:       activeCache,
	}
	return json.MarshalIndent(snap, "", "  ")
}

func (db *AppDB) ImportJSON(raw []byte) error {
	var snap dbSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("invalid db export JSON: %w", err)
	}
	if snap.Version != 0 && snap.Version != dbSnapshotVersion {
		return fmt.Errorf("unsupported db snapshot version %d", snap.Version)
	}
	kv := make(map[string]any, len(snap.KV))
	for k, v := range snap.KV {
		kv[k] = cloneAny(v)
	}
	cols := make(map[string]map[string]map[string]any, len(snap.Collections))
	for name, docs := range snap.Collections {
		normName := normalizeColName(name)
		if normName == "" {
			continue
		}
		m := make(map[string]map[string]any, len(docs))
		for id, doc := range docs {
			d := cloneDoc(doc)
			d["id"] = id
			m[id] = d
		}
		if len(m) > 0 {
			cols[normName] = m
		}
	}
	cache := make(map[string]dbCacheEntry, len(snap.Cache))
	for k, e := range snap.Cache {
		cache[k] = dbCacheEntry{Value: cloneAny(e.Value), ExpiresAt: e.ExpiresAt}
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return errors.New("app db is closed")
	}
	nowMs := db.now().UnixMilli()
	for k, e := range cache {
		if e.ExpiresAt > 0 && nowMs >= e.ExpiresAt {
			delete(cache, k)
		}
	}
	// Stage snapshot persist BEFORE mutating live in-memory maps so any disk
	// failure leaves the existing in-memory database intact.
	nextSeq := db.seq + 1
	if err := db.persistSnapshotLocked(kv, cols, cache, nextSeq); err != nil {
		return err
	}
	db.seq = nextSeq
	db.kv = kv
	db.collections = cols
	db.cache = cache
	return nil
}

// ---- Filter, sort, search & JSON cloning helpers ----

func matchesFilter(doc map[string]any, filter map[string]any) bool {
	if len(filter) == 0 {
		return true
	}
	for field, expected := range filter {
		actual, exists := lookupFieldPath(doc, field)
		if opMap, ok := expected.(map[string]any); ok && hasOperatorKeys(opMap) {
			if !matchesOperators(actual, exists, opMap) {
				return false
			}
			continue
		}
		if !exists {
			if expected == nil {
				continue
			}
			return false
		}
		if !jsonValuesEqual(actual, expected) {
			return false
		}
	}
	return true
}

func hasOperatorKeys(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	for k := range m {
		if !strings.HasPrefix(k, "$") {
			return false
		}
	}
	return true
}

func matchesOperators(actual any, exists bool, ops map[string]any) bool {
	for op, val := range ops {
		switch op {
		case "$exists":
			want, _ := val.(bool)
			if exists != want {
				return false
			}
		case "$eq":
			if !exists && val == nil {
				continue
			}
			if !exists || !jsonValuesEqual(actual, val) {
				return false
			}
		case "$ne":
			if exists && jsonValuesEqual(actual, val) {
				return false
			}
		case "$gt":
			if !exists || compareValues(actual, true, val, true) <= 0 {
				return false
			}
		case "$gte":
			if !exists || compareValues(actual, true, val, true) < 0 {
				return false
			}
		case "$lt":
			if !exists || compareValues(actual, true, val, true) >= 0 {
				return false
			}
		case "$lte":
			if !exists || compareValues(actual, true, val, true) > 0 {
				return false
			}
		case "$in":
			if !exists || !sliceContainsJSONValue(val, actual) {
				return false
			}
		case "$nin":
			if exists && sliceContainsJSONValue(val, actual) {
				return false
			}
		case "$contains":
			if !exists {
				return false
			}
			switch av := actual.(type) {
			case string:
				needle, ok := val.(string)
				if !ok || !strings.Contains(strings.ToLower(av), strings.ToLower(needle)) {
					return false
				}
			case []any:
				if !sliceContainsJSONValue(av, val) {
					return false
				}
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}

func sliceContainsJSONValue(sliceVal, target any) bool {
	arr, ok := sliceVal.([]any)
	if !ok {
		return false
	}
	for _, item := range arr {
		if jsonValuesEqual(item, target) {
			return true
		}
	}
	return false
}

func lookupFieldPath(doc map[string]any, fieldPath string) (any, bool) {
	if doc == nil || fieldPath == "" {
		return nil, false
	}
	if v, ok := doc[fieldPath]; ok {
		return v, true
	}
	if !strings.ContainsRune(fieldPath, '.') {
		return nil, false
	}
	var cur any = doc
	for _, seg := range strings.Split(fieldPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func jsonValuesEqual(a, b any) bool {
	if fa, okA := toFloat64(a); okA {
		if fb, okB := toFloat64(b); okB {
			return fa == fb
		}
		return false
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(ba) == string(bb)
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func compareValues(a any, okA bool, b any, okB bool) int {
	aNil := !okA || a == nil
	bNil := !okB || b == nil
	if aNil && bNil {
		return 0
	}
	if aNil {
		return 1 // nil sorts last
	}
	if bNil {
		return -1
	}
	if fa, ok1 := toFloat64(a); ok1 {
		if fb, ok2 := toFloat64(b); ok2 {
			if fa < fb {
				return -1
			}
			if fa > fb {
				return 1
			}
			return 0
		}
	}
	if ba, ok1 := a.(bool); ok1 {
		if bb, ok2 := b.(bool); ok2 {
			if ba == bb {
				return 0
			}
			if !ba && bb {
				return -1
			}
			return 1
		}
	}
	sa := fmt.Sprint(a)
	sb := fmt.Sprint(b)
	return strings.Compare(sa, sb)
}

func extractSearchTexts(doc map[string]any, fields []string) []string {
	var out []string
	var collect func(v any)
	collect = func(v any) {
		switch x := v.(type) {
		case string:
			if s := strings.TrimSpace(x); s != "" {
				out = append(out, s)
			}
		case []any:
			for _, item := range x {
				collect(item)
			}
		case map[string]any:
			for _, sub := range x {
				collect(sub)
			}
		}
	}
	if len(fields) == 0 {
		collect(doc)
		return out
	}
	for _, f := range fields {
		if v, ok := lookupFieldPath(doc, f); ok {
			collect(v)
		}
	}
	return out
}

func tokenizeSearch(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r > 0x7f)
	})
}

func scoreDocumentSearch(fullQuery string, queryTokens []string, texts []string) float64 {
	var total float64
	matchedTokens := make([]bool, len(queryTokens))

	for _, rawText := range texts {
		lower := strings.ToLower(rawText)
		if lower == fullQuery {
			total += 100
		} else if strings.HasPrefix(lower, fullQuery) {
			total += 70
		} else if strings.Contains(lower, fullQuery) {
			total += 50
		}

		words := tokenizeSearch(lower)
		for ti, qt := range queryTokens {
			var best float64
			for _, w := range words {
				if w == qt {
					if 25 > best {
						best = 25
					}
					break
				}
				if strings.HasPrefix(w, qt) {
					if 18 > best {
						best = 18
					}
				} else if strings.Contains(w, qt) {
					if 12 > best {
						best = 12
					}
				} else if len(qt) >= 4 {
					maxDist := 1
					if len(qt) >= 7 {
						maxDist = 2
					}
					if absInt(len(w)-len(qt)) <= maxDist && levenshteinBounded(qt, w, maxDist) <= maxDist {
						if 7 > best {
							best = 7
						}
					}
				}
			}
			if best == 0 && len(qt) >= 3 && isSubsequence(qt, lower) {
				best = 4
			}
			if best > 0 {
				matchedTokens[ti] = true
				total += best
			}
		}
	}

	if total == 0 {
		return 0
	}
	// Bonus for covering all query tokens.
	covered := 0
	for _, m := range matchedTokens {
		if m {
			covered++
		}
	}
	if covered == len(queryTokens) && len(queryTokens) > 1 {
		total += 15
	}
	return math.Round(total*100) / 100
}

func isSubsequence(needle, haystack string) bool {
	nr := []rune(needle)
	if len(nr) == 0 {
		return false
	}
	i := 0
	for _, r := range haystack {
		if r == nr[i] {
			i++
			if i == len(nr) {
				return true
			}
		}
	}
	return false
}

func levenshteinBounded(a, b string, limit int) int {
	ar := []rune(a)
	br := []rune(b)
	if absInt(len(ar)-len(br)) > limit {
		return limit + 1
	}
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		curr[0] = i
		rowMin := curr[0]
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			ins := curr[j-1] + 1
			del := prev[j] + 1
			sub := prev[j-1] + cost
			m := ins
			if del < m {
				m = del
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
			if m < rowMin {
				rowMin = m
			}
		}
		if rowMin > limit {
			return limit + 1
		}
		prev, curr = curr, prev
	}
	return prev[len(br)]
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func generateDocID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func normalizeJSONValue(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("value is not JSON-serializable: %w", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeJSONDoc(doc map[string]any) (map[string]any, error) {
	if doc == nil {
		return map[string]any{}, nil
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("document is not JSON-serializable: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func cloneDoc(doc map[string]any) map[string]any {
	if doc == nil {
		return nil
	}
	out := make(map[string]any, len(doc))
	for k, v := range doc {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneDoc(x)
	case []any:
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = cloneAny(item)
		}
		return cp
	default:
		return v
	}
}

func bytesTrimSpace(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r' || b[start] == '\n') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r' || b[end-1] == '\n') {
		end--
	}
	return b[start:end]
}

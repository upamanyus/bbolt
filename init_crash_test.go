package bbolt_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"os"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

const initTestPageSize = 4096

// initImage returns the four pages a new database's initialization writes.
func initImage(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db")
	db, err := bolt.Open(path, 0o600, &bolt.Options{PageSize: initTestPageSize})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(image) != 4*initTestPageSize {
		t.Fatalf("a new database is %d bytes, want four pages", len(image))
	}
	return image
}

// keep returns the image with the bytes keep rejects zeroed, cut to size bytes: the file a crash
// leaves when only some of an unsynced write's bytes reached the disk.
func keep(image []byte, size int, keep func(i int) bool) []byte {
	out := make([]byte, size)
	for i := 0; i < size; i++ {
		if keep(i) {
			out[i] = image[i]
		}
	}
	return out
}

func openAndUse(t *testing.T, path string) {
	t.Helper()
	db, err := bolt.Open(path, 0o600, &bolt.Options{PageSize: initTestPageSize})
	if err != nil {
		t.Fatalf("Open after an interrupted init: %v", err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucket([]byte("b"))
		if err != nil {
			return err
		}
		return b.Put([]byte("k"), []byte("v"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = bolt.Open(path, 0o600, &bolt.Options{PageSize: initTestPageSize})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("b"))
		if b == nil || !bytes.Equal(b.Get([]byte("k")), []byte("v")) {
			return errors.New("the committed key is missing")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A crash during a new database's initialization leaves part of its four pages: any subset of
// the bytes written since the last completed sync. Open initializes such a file again, so the
// database opens and works.
func TestOpen_InterruptedInit(t *testing.T) {
	const ps = initTestPageSize
	image := initImage(t)
	isMeta := func(i int) bool { return i < 2*ps }
	for _, tc := range []struct {
		name string
		file []byte
	}{
		// Before the first sync (the freelist and root pages, metas zero): any part of them.
		{"nothing-but-size", make([]byte, 4*ps)},
		{"first-page-only", make([]byte, ps)},
		{"data-pages-partial", keep(image, 3*ps+1, func(i int) bool { return !isMeta(i) })},
		{"data-pages-every-other-byte", keep(image, 4*ps, func(i int) bool { return !isMeta(i) && i%2 == 0 })},
		// Between the two syncs (the data pages synced, the metas written but not synced):
		// both meta pages torn.
		{"metas-torn-halves", keep(image, 4*ps, func(i int) bool { return !isMeta(i) || i%ps < 32 })},
		{"metas-torn-every-other-byte", keep(image, 4*ps, func(i int) bool { return !isMeta(i) || i%2 == 1 })},
		{"meta0-whole-meta1-torn", keep(image, 4*ps, func(i int) bool { return i < ps || i >= 2*ps || i%3 == 0 })},
		// The single unordered write of bbolt before this change: valid metas over a lost
		// freelist or root page (etcd-io/bbolt#567).
		{"metas-whole-freelist-lost", keep(image, 4*ps, func(i int) bool { return i < 2*ps || i >= 3*ps })},
		{"metas-whole-root-lost", keep(image, 4*ps, func(i int) bool { return i < 3*ps })},
		{"metas-whole-data-short", keep(image, 2*ps+100, func(i int) bool { return true })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			if err := os.WriteFile(path, tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			openAndUse(t, path)
		})
	}
}

// Open does not reinitialize a file holding a byte that initialization does not write: such a
// file is not one an interrupted initialization leaves, and is left unchanged.
func TestOpen_KeepsFileOutsideInitImage(t *testing.T) {
	const ps = initTestPageSize
	image := initImage(t)
	for _, tc := range []struct {
		name string
		file []byte
	}{
		{"stray-byte-in-root", func() []byte {
			f := keep(image, 4*ps, func(i int) bool { return i >= 2*ps })
			f[4*ps-1] = 0x7e
			return f
		}()},
		{"past-four-pages", make([]byte, 4*ps+1)},
		{"meta-of-another-txid", func() []byte {
			f := keep(image, 4*ps, func(i int) bool { return i >= 2*ps })
			f[16+48] = 2 // the low byte of meta 0's txid
			return f
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			if err := os.WriteFile(path, tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			db, err := bolt.Open(path, 0o600, &bolt.Options{PageSize: ps})
			if err == nil {
				db.Close()
				t.Fatal("Open accepted a file outside the init image")
			}
			if !errors.Is(err, berrors.ErrInvalid) && !errors.Is(err, berrors.ErrChecksum) {
				t.Fatalf("Open returned %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(tc.file, after) {
				t.Fatal("Open modified the file")
			}
		})
	}
}

// A database whose initialization completed, and one with committed data, open unchanged.
func TestOpen_CompletedInitNotReinitialized(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	openAndUse(t, path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{PageSize: initTestPageSize})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("Open rewrote a database with committed data")
	}
}

// Init's whole image is not an interrupted initialization: Open opens it at its newest meta and
// writes nothing to it. (A file of init's bytes and zeros with one meta page torn is one:
// TestOpen_InitImageWithoutValidMetaOverPagesReinitialized.)
func TestOpen_InitImageWithValidMetaNotReinitialized(t *testing.T) {
	const ps = initTestPageSize
	image := initImage(t)
	for _, tc := range []struct {
		name string
		file []byte
		txid int // the transaction ID of the meta Open opens at
	}{
		{"whole-image", image, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			if err := os.WriteFile(path, tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			db, err := bolt.Open(path, 0o600, &bolt.Options{PageSize: ps})
			if err != nil {
				t.Fatal(err)
			}
			tx, err := db.Begin(false)
			if err != nil {
				t.Fatal(err)
			}
			if got := tx.ID(); got != tc.txid {
				t.Errorf("Open opened at txid %d, want %d", got, tc.txid)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Open poisons a zeroed (invalid) meta slot beside a valid one
			// (poisonInvalidMeta): only that slot's checksum may change, to
			// the complement of its fields' FNV-64a.
			if want := poisonedImage(tc.file, ps); !bytes.Equal(want, after) {
				t.Fatal("Open modified the file beyond poisoning an invalid meta slot")
			}
		})
	}
}

// Init's image with a meta page that is not a valid meta (the second write of init torn: one or
// both meta pages zero), or with a valid meta naming a freelist or root page past the file's end,
// is an interrupted initialization: Open initializes it again (the file becomes init's
// whole image) and the database works.
func TestOpen_InitImageWithoutValidMetaOverPagesReinitialized(t *testing.T) {
	const ps = initTestPageSize
	image := initImage(t)
	isMeta := func(i int) bool { return i < 2*ps }
	for _, tc := range []struct {
		name string
		file []byte
	}{
		{"metas-zero", keep(image, 4*ps, func(i int) bool { return !isMeta(i) })},
		{"meta1-zeroed", keep(image, 4*ps, func(i int) bool { return i < ps || i >= 2*ps })},
		{"meta0-zeroed", keep(image, 4*ps, func(i int) bool { return i >= ps })},
		{"meta1-first-half-lost", keep(image, 4*ps, func(i int) bool { return i < ps || i >= ps+ps/2 })},
		{"root-page-past-end", keep(image, 3*ps, func(i int) bool { return true })},
		{"freelist-page-past-end", keep(image, 2*ps, func(i int) bool { return true })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			if err := os.WriteFile(path, tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			db, err := bolt.Open(path, 0o600, &bolt.Options{PageSize: ps})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(image, after) {
				t.Fatal("Open did not initialize the file again")
			}
			openAndUse(t, path)
		})
	}
}

// poisonedImage is file with poisonInvalidMeta applied: when exactly one of the
// two meta pages validates, the other's checksum is the complement of the
// FNV-64a of its 56 field bytes.
func poisonedImage(file []byte, ps int) []byte {
	out := append([]byte(nil), file...)
	if len(out) < 2*ps {
		return out
	}
	const off, nfields = 16, 56
	sum := func(p []byte) uint64 {
		h := fnv.New64a()
		_, _ = h.Write(p[off : off+nfields])
		return h.Sum64()
	}
	valid := func(p []byte) bool {
		m := p[off:]
		return binary.LittleEndian.Uint32(m[0:4]) == 0xED0CDAED &&
			binary.LittleEndian.Uint32(m[4:8]) == 2 &&
			binary.LittleEndian.Uint64(m[nfields:nfields+8]) == sum(p)
	}
	p0, p1 := out[:ps], out[ps:2*ps]
	v0, v1 := valid(p0), valid(p1)
	if v0 == v1 {
		return out
	}
	p := p1
	if v1 {
		p = p0
	}
	binary.LittleEndian.PutUint64(p[off+nfields:off+nfields+8], ^sum(p))
	return out
}

// A power loss during init's meta write can keep meta page 0 (txid 0) and tear meta page 1. Open
// initializes such a file again, so no read transaction has txid 0: a reader of txid 0 made the
// release of pending pages (tid-1) wrap, and its pages were reallocated and overwritten while it
// was open.
func TestOpen_TornInitMetaReaderPagesKept(t *testing.T) {
	const ps = initTestPageSize
	image := initImage(t)
	file := keep(image, 4*ps, func(i int) bool { return i < ps || i >= 2*ps })
	path := filepath.Join(t.TempDir(), "db")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	// A large initial mapping, as etcd's backend uses, so that the writers below never remap
	// under the open reader.
	db, err := bolt.Open(path, 0o600, &bolt.Options{PageSize: ps, InitialMmapSize: 1 << 24})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reader, err := db.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	if reader.ID() == 0 {
		t.Error("Open kept a torn init: the reader has txid 0")
	}
	const root = 3 // the root page of init's empty database
	rootImage := image[root*ps : (root+1)*ps]
	for i := 0; i < 20; i++ {
		if err := db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucket([]byte{byte('a' + i)})
			if err != nil {
				return err
			}
			return b.Put([]byte("k"), []byte("v"))
		}); err != nil {
			t.Fatal(err)
		}
		cur, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(cur[root*ps:(root+1)*ps], rootImage) {
			t.Fatalf("after %d commits, the open reader's root page %d was overwritten", i+1, root)
		}
		if k, _ := reader.Cursor().First(); k != nil {
			t.Fatalf("after %d commits, the open reader sees key %q in its empty snapshot", i+1, k)
		}
	}
}

package bbolt_test

import (
	"bytes"
	"encoding/binary"
	"hash/fnv"
	"os"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// A meta page: the 16-byte page header, then the meta's 56 field bytes and its
// 8-byte checksum (FNV-64a of the fields, little-endian).
const (
	metaOff     = 16
	metaFields  = 56
	checksumOff = metaOff + metaFields
)

func fieldsSum(page []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(page[metaOff : metaOff+metaFields])
	return h.Sum64()
}

func checksumOf(page []byte) uint64 {
	return binary.LittleEndian.Uint64(page[checksumOff : checksumOff+8])
}

func metaValid(page []byte) bool {
	return checksumOf(page) == fieldsSum(page)
}

// newDBFile creates a database with one key and returns its path and page size.
func newDBFile(t *testing.T) (string, int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db")
	db, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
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
	ps := db.Info().PageSize
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path, ps
}

func readPage(t *testing.T, path string, ps, i int) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, ps)
	if _, err := f.ReadAt(buf, int64(i*ps)); err != nil {
		t.Fatal(err)
	}
	return buf
}

func writePage(t *testing.T, path string, ps, i int, page []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(page, int64(i*ps)); err != nil {
		t.Fatal(err)
	}
}

// tear makes meta page i invalid as a torn write can: its last checksum byte
// changed, the fields untouched.
func tear(t *testing.T, path string, ps, i int) []byte {
	t.Helper()
	page := readPage(t, path, ps, i)
	page[checksumOff+7] ^= 0x5a
	if metaValid(page) {
		t.Fatal("torn page still validates")
	}
	writePage(t, path, ps, i, page)
	return page
}

// otherSlot is the meta slot that is not the latest valid one (the older txid):
// tearing it keeps the database openable from the other.
func olderSlot(t *testing.T, path string, ps int) int {
	t.Helper()
	txid := func(p []byte) uint64 { return binary.LittleEndian.Uint64(p[metaOff+48 : metaOff+56]) }
	if txid(readPage(t, path, ps, 0)) < txid(readPage(t, path, ps, 1)) {
		return 0
	}
	return 1
}

// A writable, syncing Open poisons an invalid meta slot: its checksum becomes
// the complement of the one its fields need, its fields unchanged; the database
// opens and keeps its data.
func TestOpenPoisonsInvalidMeta(t *testing.T) {
	path, ps := newDBFile(t)
	j := olderSlot(t, path, ps)
	torn := tear(t, path, ps, j)

	db, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *bolt.Tx) error {
		if v := tx.Bucket([]byte("b")).Get([]byte("k")); !bytes.Equal(v, []byte("v")) {
			t.Fatalf("got %q", v)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	got := readPage(t, path, ps, j)
	// Close may have committed nothing; the slot is the poisoned torn page unless a
	// commit since rewrote it (none did: View only).
	if !bytes.Equal(got[:checksumOff], torn[:checksumOff]) {
		t.Fatal("poisoning changed bytes before the checksum")
	}
	if checksumOf(got) != ^fieldsSum(got) {
		t.Fatalf("checksum %x, want the complement %x", checksumOf(got), ^fieldsSum(got))
	}
	if !bytes.Equal(got[checksumOff+8:], torn[checksumOff+8:]) {
		t.Fatal("poisoning changed bytes after the checksum")
	}
}

// Read-only, NoSync and all-valid Opens leave the meta pages alone.
func TestOpenPoisonNoOps(t *testing.T) {
	t.Run("both valid", func(t *testing.T) {
		path, ps := newDBFile(t)
		before := [2][]byte{readPage(t, path, ps, 0), readPage(t, path, ps, 1)}
		db, err := bolt.Open(path, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if !bytes.Equal(readPage(t, path, ps, i), before[i]) {
				t.Fatalf("meta page %d changed", i)
			}
		}
	})
	for _, c := range []struct {
		name string
		opts *bolt.Options
	}{
		{"read-only", &bolt.Options{ReadOnly: true}},
		{"NoSync", &bolt.Options{NoSync: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, ps := newDBFile(t)
			j := olderSlot(t, path, ps)
			torn := tear(t, path, ps, j)
			db, err := bolt.Open(path, 0600, c.opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(readPage(t, path, ps, j), torn) {
				t.Fatal("the invalid slot was rewritten")
			}
		})
	}
}

// No per-byte mix of a torn slot and its poisoned version validates: the two
// share their fields, and every checksum byte of the poisoned page differs from
// the byte the fields need (exhaustively over the 2^8 choices of the checksum's
// bytes).
func TestPoisonMixesNeverValidate(t *testing.T) {
	path, ps := newDBFile(t)
	j := olderSlot(t, path, ps)
	torn := tear(t, path, ps, j)
	want := fieldsSum(torn)
	poisoned := append([]byte(nil), torn...)
	binary.LittleEndian.PutUint64(poisoned[checksumOff:checksumOff+8], ^want)
	for mask := 0; mask < 256; mask++ {
		mix := append([]byte(nil), torn...)
		for b := 0; b < 8; b++ {
			if mask&(1<<b) != 0 {
				mix[checksumOff+b] = poisoned[checksumOff+b]
			}
		}
		if metaValid(mix) {
			t.Fatalf("mix %08b validates", mask)
		}
	}
}

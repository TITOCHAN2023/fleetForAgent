package receipts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/vault"
)

var testDigest = strings.Repeat("a", 64)

func mustOpen(t *testing.T, dir string, c *vault.Cipher) *Store {
	t.Helper()
	s, err := Open(dir, c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustRun(t *testing.T, s *Store, id string) {
	t.Helper()
	q, err := s.Claim(id, testDigest, time.Now().Add(time.Hour))
	if err != nil || !q.Execute {
		t.Fatalf("%s refused: %+v %v", id, q, err)
	}
	if err := s.Complete(id, json.RawMessage(`"`+id+`"`)); err != nil {
		t.Fatal(err)
	}
}

// indexSize also enforces what released versions require in order to open.
func indexSize(t *testing.T, s *Store) int {
	t.Helper()
	b, err := s.objects.Read("index")
	if err != nil {
		t.Fatal(err)
	}
	var index map[string]Entry
	if err := json.Unmarshal(b, &index); err != nil {
		t.Fatal(err)
	}
	if len(index) > 512 {
		t.Fatalf("index has %d entries; older versions could not open it", len(index))
	}
	return len(index)
}

func mustNotRun(t *testing.T, s *Store, id string) {
	t.Helper()
	if q, err := s.Claim(id, testDigest, time.Now().Add(time.Hour)); q.Execute {
		t.Fatalf("%s would run twice (%v)", id, err)
	}
}

func TestSequentialCommandsAreUnlimitedAndNeverRepeat(t *testing.T) {
	dir := t.TempDir()
	c, _ := vault.New(bytes.Repeat([]byte{42}, 32))
	s := mustOpen(t, dir, c)
	const n = 1100
	for i := 0; i < n; i++ {
		mustRun(t, s, fmt.Sprintf("c%d", i))
		if i%50 == 0 {
			indexSize(t, s)
		}
	}
	check := func(s *Store) {
		t.Helper()
		for i := 0; i < n; i++ {
			mustNotRun(t, s, fmt.Sprintf("c%d", i))
		}
		if _, err := s.Claim("c0", testDigest, time.Now().Add(time.Hour)); !errors.Is(err, ErrReplyEvicted) {
			t.Fatalf("evicted receipt: %v", err)
		}
		q, err := s.Claim(fmt.Sprintf("c%d", n-300), testDigest, time.Now().Add(time.Hour))
		if err != nil || string(q.Reply) != fmt.Sprintf(`"c%d"`, n-300) {
			t.Fatalf("recent reply lost: %+v %v", q, err)
		}
	}
	check(s)
	s.Close()
	s = mustOpen(t, dir, c)
	check(s)
	size := indexSize(t, s)
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Live replies, the index and a few retired slots; not one file per command.
	if len(files) > size+1+8 {
		t.Fatalf("%d files for %d receipts: evicted replies left on disk", len(files), size)
	}
}

func TestManyUnfinishedCommandsAreAcceptedAndFinishNormally(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, nil)
	const n = 700
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("p%d", i)
		if q, err := s.Claim(id, testDigest, time.Now().Add(time.Hour)); err != nil || !q.Execute {
			t.Fatalf("%s refused: %v", id, err)
		}
	}
	indexSize(t, s)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("p%d", i)
		if q, err := s.Lookup(id); err != nil || !q.Interrupted {
			t.Fatalf("unfinished %s forgotten: %v", id, err)
		}
		mustNotRun(t, s, id)
	}
	if _, err := s.Claim("p0", strings.Repeat("b", 64), time.Now().Add(time.Hour)); err == nil {
		t.Fatal("spilled receipt accepted different input")
	}
	// p0 left the index long ago; its outcome must still be recorded.
	if err := s.Complete("p0", json.RawMessage(`"p0"`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Defer("p1", json.RawMessage(`"consent"`)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = mustOpen(t, dir, nil)
	if q, err := s.Claim("p0", testDigest, time.Now().Add(time.Hour)); err != nil || string(q.Reply) != `"p0"` {
		t.Fatalf("spilled command lost its reply: %+v %v", q, err)
	}
	if q, err := s.Claim("p1", testDigest, time.Now().Add(time.Hour)); err != nil || !q.Execute {
		t.Fatalf("spilled consent cannot be retried: %+v %v", q, err)
	}
	for i := 2; i < n; i++ {
		mustNotRun(t, s, fmt.Sprintf("p%d", i))
	}
	indexSize(t, s)
}

func writeOldIndex(t *testing.T, dir string, make func(i int) Entry) {
	t.Helper()
	objects, err := vault.OpenObjects(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	index := map[string]Entry{}
	for i := 0; i < 512; i++ {
		id := fmt.Sprintf("old%d", i)
		index[id] = make(i)
		if index[id].Complete {
			if err := objects.Write("reply/"+id, []byte(`"old"`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	b, _ := json.Marshal(index)
	if err := objects.Write("index", b); err != nil {
		t.Fatal(err)
	}
}

func TestRestartWithFullOldIndexAcceptsCommands(t *testing.T) {
	now := time.Now()
	for name, entry := range map[string]func(int) Entry{
		"completed": func(i int) Entry {
			return Entry{Digest: testDigest, Expires: now.Add(30*time.Minute + time.Duration(i)*time.Second).UnixMilli(), Complete: true}
		},
		"interrupted": func(int) Entry { return Entry{Digest: testDigest, Expires: now.Add(time.Hour).UnixMilli()} },
		"interrupted long ago": func(int) Entry {
			return Entry{Digest: testDigest, Expires: now.Add(-240 * time.Hour).UnixMilli()}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeOldIndex(t, dir, entry)
			s := mustOpen(t, dir, nil)
			for i := 0; i < 200; i++ {
				mustRun(t, s, fmt.Sprintf("new%d", i))
			}
			for restart := 0; restart < 2; restart++ {
				for i := 0; i < 512; i++ {
					mustNotRun(t, s, fmt.Sprintf("old%d", i))
				}
				indexSize(t, s)
				s.Close()
				s = mustOpen(t, dir, nil)
			}
		})
	}
}

func TestInterruptedCommandsDoNotCrowdOutReplies(t *testing.T) {
	dir := t.TempDir()
	writeOldIndex(t, dir, func(int) Entry {
		return Entry{Digest: testDigest, Expires: time.Now().Add(-time.Hour).UnixMilli()}
	})
	s := mustOpen(t, dir, nil)
	for i := 0; i < 300; i++ {
		mustRun(t, s, fmt.Sprintf("n%d", i))
	}
	for i := 0; i < 300; i++ {
		if q, err := s.Lookup(fmt.Sprintf("n%d", i)); err != nil || len(q.Reply) == 0 {
			t.Fatalf("reply n%d displaced by interrupted commands: %v", i, err)
		}
	}
}

func TestRetiredIDsExpireAndLeaveNoFiles(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, nil)
	now := time.Now().UnixMilli()
	index := map[string]Entry{}
	for i := 0; i < 512; i++ {
		index[fmt.Sprintf("r%d", i)] = Entry{Digest: testDigest, Expires: now + 1000, Complete: true, Finished: now + int64(i)}
	}
	if err := s.spill.makeRoom(s.objects, index, now); err != nil {
		t.Fatal(err)
	}
	if !s.spill.isRetired("r0", now) || s.spill.isRetired("r0", now+2000) || s.spill.isRetired("r511", now) {
		t.Fatal("wrong retired set")
	}
	s.spill.dropExpired(s.objects, now+2000)
	if files, _ := filepath.Glob(filepath.Join(dir, "*.obj")); len(files) != 0 {
		t.Fatalf("expired retired ids left %d files", len(files))
	}
}

func TestFailedSpillWriteRefusesInsteadOfForgetting(t *testing.T) {
	dir := t.TempDir()
	writeOldIndex(t, dir, func(int) Entry {
		return Entry{Digest: testDigest, Expires: time.Now().Add(time.Hour).UnixMilli()}
	})
	s := mustOpen(t, dir, nil)
	// A directory in place of the object makes only the spill write fail.
	block := filepath.Join(dir, hashID("pending")+".obj")
	if err := os.Mkdir(block, 0700); err != nil {
		t.Fatal(err)
	}
	if q, err := s.Claim("new", testDigest, time.Now().Add(time.Hour)); err == nil || q.Execute {
		t.Fatal("command started although older intents could not be recorded")
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	s = mustOpen(t, dir, nil)
	for i := 0; i < 512; i++ {
		mustNotRun(t, s, fmt.Sprintf("old%d", i))
	}
	mustRun(t, s, "new")
}

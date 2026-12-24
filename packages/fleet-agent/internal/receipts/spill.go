package receipts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/vault"
)

const (
	// Released versions refuse to open an index with more than 512 entries, so
	// the file stays within that for rollback. It is not a limit on commands:
	// makeRoom moves older entries out of the index instead of refusing work.
	maxIndex = 512
	// Trimming below the maximum lets one spill write serve many claims.
	trimIndex   = 384
	maxPending  = 256
	trimPending = 128
	retiredSlot = 64
)

// ErrReplyEvicted means the command already ran, but newer commands displaced
// its stored reply. It must not run again under the same correlation.
var ErrReplyEvicted = errors.New("command already executed and was not run again; its stored result was displaced by newer commands")

// spill remembers ids displaced from the index. Older versions ignore it.
type spill struct {
	// pending holds unknown outcomes, by id hash. They never expire: only a
	// crash or very many concurrent commands add entries here.
	pending map[string]Entry
	// retired holds id hash -> expiry of executed commands whose reply was
	// dropped. Slots are chosen by expiry minute, so they age out together and
	// a write touches only the affected minutes.
	retired [retiredSlot]map[string]int64
}

func hashID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func retiredName(slot int) string { return fmt.Sprintf("retired/%d", slot) }

func (p *spill) load(objects *vault.Objects) error {
	p.pending = map[string]Entry{}
	if err := readMap(objects, "pending", &p.pending); err != nil {
		return err
	}
	for _, e := range p.pending {
		if len(e.Digest) != 64 || e.Complete {
			return errors.New("invalid pending invocation receipt")
		}
	}
	for slot := range p.retired {
		if err := readMap(objects, retiredName(slot), &p.retired[slot]); err != nil {
			return err
		}
	}
	p.dropExpired(objects, time.Now().UnixMilli())
	return nil
}

func readMap[V any](objects *vault.Objects, name string, out *map[string]V) error {
	b, err := objects.Read(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if json.Unmarshal(b, out) != nil || *out == nil {
		return errors.New("invalid invocation receipt " + name)
	}
	return nil
}

func writeMap[V any](objects *vault.Objects, name string, value map[string]V) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return objects.Write(name, b)
}

func (p *spill) isRetired(id string, now int64) bool {
	key := hashID(id)
	for _, slot := range p.retired {
		if expires, ok := slot[key]; ok && expires >= now {
			return true
		}
	}
	return false
}

func (p *spill) dropExpired(objects *vault.Objects, now int64) {
	for i, slot := range p.retired {
		if len(slot) == 0 {
			continue
		}
		for key, expires := range slot {
			if expires < now {
				delete(slot, key)
			}
		}
		if len(slot) == 0 {
			_ = objects.Remove(retiredName(i))
		}
	}
}

// makeRoom trims index in place after durably recording what it removes.
func (p *spill) makeRoom(objects *vault.Objects, index map[string]Entry, now int64) error {
	var pending, complete []string
	for id, e := range index {
		if e.Complete {
			complete = append(complete, id)
		} else {
			pending = append(pending, id)
		}
	}
	sort.Slice(pending, func(i, j int) bool { return index[pending[i]].Expires < index[pending[j]].Expires })
	sort.Slice(complete, func(i, j int) bool { return finishedAt(index[complete[i]]) < finishedAt(index[complete[j]]) })

	// Move out intents past their deadline, and the oldest of an unusually
	// large set, so unfinished work cannot crowd out recent replies.
	move := 0
	for move < len(pending) && index[pending[move]].Expires < now {
		move++
	}
	if len(pending)-move > maxPending {
		move = len(pending) - trimPending
	}
	if move > 0 {
		for _, id := range pending[:move] {
			p.pending[hashID(id)] = index[id]
		}
		if err := writeMap(objects, "pending", p.pending); err != nil {
			return err
		}
		for _, id := range pending[:move] {
			delete(index, id)
		}
	}

	if len(index) <= trimIndex {
		return nil
	}
	evict := complete[:len(index)-trimIndex]
	p.dropExpired(objects, now)
	changed := map[int]bool{}
	for _, id := range evict {
		e := index[id]
		if e.Retryable {
			continue // Nothing happened yet, so running it later is correct.
		}
		slot := int(e.Expires / time.Minute.Milliseconds() % retiredSlot)
		if p.retired[slot] == nil {
			p.retired[slot] = map[string]int64{}
		}
		p.retired[slot][hashID(id)] = e.Expires
		changed[slot] = true
	}
	for slot := range changed {
		if err := writeMap(objects, retiredName(slot), p.retired[slot]); err != nil {
			return err
		}
	}
	for _, id := range evict {
		delete(index, id)
	}
	return nil
}

func finishedAt(e Entry) int64 {
	if e.Finished > 0 {
		return e.Finished
	}
	return e.Expires - time.Hour.Milliseconds()
}

// forgetPending runs after the index durably holds the outcome. If this write
// fails, the stale entry can only refuse a rerun, never allow one.
func (p *spill) forgetPending(objects *vault.Objects, id string) {
	delete(p.pending, hashID(id))
	_ = writeMap(objects, "pending", p.pending)
}

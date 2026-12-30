package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/filelock"
	"github.com/TITOCHAN2023/fleetForAgent/internal/trust"
	"github.com/TITOCHAN2023/fleetForAgent/internal/vault"
)

// replayLog remembers which commands already arrived, across restarts, so the
// hub cannot deliver one twice. A record may go once its command has expired.
//
// Clocks can jump back, which would make an expired command current again. The
// log therefore keeps the latest expiry it ever dropped, and refuses anything
// that ends no later than that.
type replayLog struct {
	path string

	mu    sync.Mutex
	file  os.FileInfo // the file that read counts into; compact replaces it
	read  int64       // bytes of it already in seen
	seen  map[trust.MessageID]int64
	floor int64 // milliseconds
}

const (
	replayCompactAt = 4096
	replayLockWait  = 2 * time.Second
)

var errReplay = errors.New("this command was already delivered once")

// Accept records a command, or refuses it. The record is on disk before Accept
// returns; without it the command must not run.
func (l *replayLog) Accept(id trust.MessageID, expires, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	// During a restart the old and the new process briefly share this file.
	unlock, err := l.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := l.catchUp(); err != nil {
		return err
	}
	if _, ok := l.seen[id]; ok || expires.UnixMilli() <= l.floor {
		return errReplay
	}
	if len(l.seen) >= replayCompactAt {
		if err := l.compact(now); err != nil {
			return err
		}
		if expires.UnixMilli() <= l.floor {
			return errReplay
		}
	}
	line := replayLine(id, expires.UnixMilli())
	file, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(line)
	if err == nil {
		err = file.Sync()
	}
	if err == nil {
		l.file, err = file.Stat()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	l.seen[id] = expires.UnixMilli()
	l.read += int64(len(line))
	return nil
}

func (l *replayLog) lock() (func(), error) {
	deadline := time.Now().Add(replayLockWait)
	for {
		unlock, err := filelock.Acquire(l.path + ".lock")
		if err == nil || time.Now().After(deadline) {
			return unlock, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func replayLine(id trust.MessageID, expires int64) string {
	return fmt.Sprintf("%s %d\n", hex.EncodeToString(id[:]), expires)
}

// The floor is stored as the record of an all-zero ID.
var replayFloorID trust.MessageID

// catchUp reads what this process has not seen yet. A line it cannot read means
// an unknown command may have run, so it is an error.
func (l *replayLog) catchUp() error {
	file, err := os.Open(l.path)
	if os.IsNotExist(err) {
		l.seen, l.file, l.read = map[trust.MessageID]int64{}, nil, 0
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if l.seen == nil || info.Size() < l.read || !os.SameFile(l.file, info) {
		l.seen, l.read = map[trust.MessageID]int64{}, 0
	}
	l.file = info
	if _, err := file.Seek(l.read, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	// A crash can cut the last line short. Its command never ran, because
	// running waits for the write; ending the line keeps the next one readable.
	if n := len(data); n > 0 && data[n-1] != '\n' {
		cut := int64(strings.LastIndexByte(string(data), '\n') + 1)
		if err := os.Truncate(l.path, l.read+cut); err != nil {
			return err
		}
		data = data[:cut]
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var id trust.MessageID
		var text string
		var expires int64
		if _, err := fmt.Sscanf(line, "%32s %d", &text, &expires); err != nil {
			return fmt.Errorf("%s is damaged: %w", l.path, err)
		}
		raw, err := hex.DecodeString(text)
		if err != nil || len(raw) != len(id) {
			return fmt.Errorf("%s is damaged", l.path)
		}
		copy(id[:], raw)
		if id == replayFloorID {
			l.floor = max(l.floor, expires)
			continue
		}
		l.seen[id] = expires
	}
	l.read += int64(len(data))
	return nil
}

// compact drops expired records and raises the floor over them. Current ones
// always stay: refusing new commands is better than forgetting one that ran.
func (l *replayLog) compact(now time.Time) error {
	limit := now.UnixMilli()
	floor := l.floor
	kept := make(map[trust.MessageID]int64, len(l.seen))
	for id, expires := range l.seen {
		if expires <= limit {
			floor = max(floor, expires)
		} else {
			kept[id] = expires
		}
	}
	if len(kept) >= replayCompactAt {
		return errors.New("too many commands at once; try again in a few minutes")
	}
	var out strings.Builder
	out.WriteString(replayLine(replayFloorID, floor))
	for id, expires := range kept {
		out.WriteString(replayLine(id, expires))
	}
	if err := vault.WriteAtomic(l.path, []byte(out.String())); err != nil {
		return err
	}
	info, err := os.Stat(l.path)
	if err != nil {
		return err
	}
	l.seen, l.floor, l.file, l.read = kept, floor, info, int64(out.Len())
	return nil
}

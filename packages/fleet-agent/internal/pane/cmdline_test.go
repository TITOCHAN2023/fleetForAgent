package pane

import (
	"strings"
	"testing"
	"time"
)

func TestBuildWindowsCmdLinePreservesQuotes(t *testing.T) {
	cases := []struct {
		name    string
		comspec string
		cmd     string
		want    string
	}{
		{
			name:    "default comspec simple",
			comspec: "",
			cmd:     `echo hello`,
			want:    `cmd.exe /D /S /C "echo hello"`,
		},
		{
			name:    "embedded double quotes not escaped with backslash",
			comspec: `C:\Windows\system32\cmd.exe`,
			cmd:     `python -c "import sys; print('ok')"`,
			want:    `C:\Windows\system32\cmd.exe /D /S /C "python -c "import sys; print('ok')""`,
		},
		{
			name:    "multiple quoted arguments and headers",
			comspec: `C:\Windows\system32\cmd.exe`,
			cmd:     `curl -H "X-Token: abc" "https://example.com/a b"`,
			want:    `C:\Windows\system32\cmd.exe /D /S /C "curl -H "X-Token: abc" "https://example.com/a b""`,
		},
		{
			name:    "comspec with spaces gets quoted",
			comspec: `C:\Program Files\Shell\cmd.exe`,
			cmd:     `"C:\Program Files\Git\bin\git.exe" status`,
			want:    `"C:\Program Files\Shell\cmd.exe" /D /S /C ""C:\Program Files\Git\bin\git.exe" status"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildWindowsCmdLine(tc.comspec, tc.cmd)
			if got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
			if strings.Contains(got, `\"`) {
				t.Fatalf("cmd.exe command line must not contain backslash-escaped quotes: %s", got)
			}
		})
	}
}

func TestSpawnOneshotForDrainsAllOutputBeforeFinishing(t *testing.T) {
	s := NewSupervisor()
	t.Cleanup(s.KillAllLive)
	// Repeatedly run short oneshot commands to ensure drain() finishes before
	// cmd.Wait() closes pipes and marks p.running = false.
	for i := 0; i < 15; i++ {
		p, err := s.spawnOneshotFor("fp", "drain-race-"+string(rune('a'+i)), "echo first-line && echo final-marker")
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if done, _ := p.Finished(); done {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		done, code := p.Finished()
		if !done {
			t.Fatalf("iter %d: did not finish", i)
		}
		out, stderr := p.ResultText()
		if code != 0 || !strings.Contains(out, "first-line") || !strings.Contains(out, "final-marker") {
			t.Fatalf("iter %d: code=%d stdout=%q stderr=%q", i, code, out, stderr)
		}
	}
}

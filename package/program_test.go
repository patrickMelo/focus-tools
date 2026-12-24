//go:build linux

package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func shell(script string) Program {
	return Program{Name: "sh", Arguments: []string{"-c", script}}
}

func TestProgram(t *testing.T) {
	folder := t.TempDir()

	for _, test := range []struct {
		name     string
		program  Program
		expected Ended
	}{
		{"both outputs", shell("echo one; echo two >&2; echo three"), Ended{Output: "one\ntwo\nthree\n"}},
		{"exit code", shell("echo no; exit 3"), Ended{Output: "no\n", ExitCode: 3}},
		{"signal", shell("kill -9 $$"), Ended{ExitCode: -1, Signal: "killed"}},
		{"empty input", Program{Name: "cat"}, Ended{}},
		{"input", Program{Name: "cat", Input: strings.NewReader("given")}, Ended{Output: "given"}},
		{"input not read", Program{Name: "true", Input: strings.NewReader(strings.Repeat("x", 1<<20))}, Ended{}},
		{"environment", Program{Name: "sh", Arguments: []string{"-c", "echo $WORD"}, Environment: []string{"WORD=hello"}}, Ended{Output: "hello\n"}},
		{"folder", Program{Name: "pwd", Folder: folder}, Ended{Output: folder + "\n"}},
		{"folder in the environment", Program{Name: "printenv", Arguments: []string{"PWD"}, Folder: folder}, Ended{Output: folder + "\n"}},
		{"no shell", Program{Name: "echo", Arguments: []string{"$HOME; ls"}}, Ended{Output: "$HOME; ls\n"}},
		{"long", Program{Name: "sh", Arguments: []string{"-c", "echo first; head -c 5000000 /dev/zero; echo last"}, MaxOutput: 12}, Ended{Output: "first\n\n[4999999 bytes were not kept]\n\x00last\n", LeftOut: 4999999}},
	} {
		ended, err := test.program.Run(context.Background())

		if err != nil || ended != test.expected {
			t.Errorf("%s: got %+v and %v, expected %+v", test.name, ended, err, test.expected)
		}
	}
}

func TestProgramOutputApart(t *testing.T) {
	var output, watched bytes.Buffer
	program := shell("echo data; echo problem >&2")
	program.Output, program.Watch = &output, &watched
	ended, err := program.Run(context.Background())

	if err != nil || output.String() != "data\n" || ended.Output != "problem\n" || watched.String() != "problem\n" {
		t.Errorf("%q, %+v, %q, %v", output.String(), ended, watched.String(), err)
	}

	// One that refuses what it is given must not stop the program.
	program = shell("head -c 1000000 /dev/zero; echo done >&2")
	program.Output = brokenWriter{}
	ended, _ = program.Run(context.Background())

	if ended.Output != "done\n" {
		t.Errorf("%+v", ended)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("full") }

func TestProgramDoesNotStart(t *testing.T) {
	ended, err := Program{Name: "no-such-program"}.Run(context.Background())
	expectError(t, err, "no-such-program is not installed", "tell the user")

	if result := ended.Result(); result.Measure != "" || result.Outcome != Failed {
		t.Errorf("a program that never ran: %+v", result)
	}

	_, err = Program{Name: "true", Folder: "/not/there"}.Run(context.Background())
	expectError(t, err, "/not/there", "does not exist")

	_, err = Program{Name: "/etc/passwd"}.Run(context.Background())
	expectError(t, err, "could not be started")

	ctx, stop := context.WithCancel(context.Background())
	stop()

	_, err = Program{Name: "true"}.Run(ctx)
	expectError(t, err, "canceled")
}

func isGone(id string) bool {
	number, err := strconv.Atoi(strings.TrimSpace(id))

	if err != nil {
		return false
	}

	// What was killed may wait for its new parent to notice.
	for range 100 {
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", number))

		if err != nil || strings.Contains(string(status), ") Z ") {
			return true
		}

		time.Sleep(10 * time.Millisecond)
	}

	syscall.Kill(number, syscall.SIGKILL)

	return false
}

func TestProgramLeavesNothing(t *testing.T) {
	started := time.Now()
	ended, err := shell("sleep 60 & echo $!").Run(context.Background())

	if err != nil || !isGone(ended.Output) || time.Since(started) > 5*time.Second {
		t.Errorf("%+v, %v, after %s", ended, err, time.Since(started))
	}

	// Stopped, politely first.
	ctx, stop := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer stop()

	ended, err = shell("trap 'echo bye; exit 5' TERM; echo ready; while :; do sleep 0.01; done").Run(ctx)
	expectError(t, err, "deadline")

	if ended.Output != "ready\nbye\n" || ended.ExitCode != 5 {
		t.Errorf("%+v", ended)
	}

	// And then not, with what it started.
	program := shell("trap '' TERM; sleep 60 & echo $!; wait; sleep 60")
	program.StopTime = 50 * time.Millisecond
	process, err := program.Start()
	expectError(t, err)

	for process.Recent() == "" {
		time.Sleep(time.Millisecond)
	}

	ended = process.Stop()

	if ended.Signal != "killed" || !isGone(ended.Output) || process.Stop() != ended {
		t.Errorf("%+v", ended)
	}
}

func TestKillDoesNotWait(t *testing.T) {
	// It does not end when asked to, and neither does what it starts.
	started, output := io.Pipe()
	process, err := Program{Name: "sh", Arguments: []string{"-c", `trap "" TERM; sleep 20 & echo started; wait; sleep 20`}, Output: output, StopTime: time.Minute}.Start()
	expectError(t, err)
	bufio.NewReader(started).ReadString('\n')

	before := time.Now()
	process.Kill()
	process.Kill()

	select {
	case <-process.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("it still runs")
	}

	if ended := process.Ended(); ended.Signal != "killed" || time.Since(before) > 5*time.Second {
		t.Errorf("%+v after %s", ended, time.Since(before))
	}

	process.Kill() // nothing is left to reach
}

// Once a program is gone, another may get its number.
func TestStoppingDoesNotReachOthers(t *testing.T) {
	other, err := Program{Name: "sleep", Arguments: []string{"20"}}.Start()
	expectError(t, err)

	defer other.Stop()

	// It has ended, but is not done, as nobody reads what it wrote.
	_, nobody := io.Pipe()
	process, err := Program{Name: "echo", Arguments: []string{"x"}, Output: nobody}.Start()
	expectError(t, err)

	<-process.ended
	process.id = other.id
	process.Stop()

	select {
	case <-other.Done():
		t.Errorf("another program was stopped: %+v", other.Ended())
	case <-time.After(200 * time.Millisecond):
	}
}

type slowWriter struct{ size int }

func (slow *slowWriter) Write(data []byte) (int, error) {
	time.Sleep(200 * time.Millisecond)
	slow.size += len(data)

	return len(data), nil
}

func TestProgramOutputToSlowReader(t *testing.T) {
	output := &slowWriter{}
	_, err := Program{Name: "head", Arguments: []string{"-c", "150000", "/dev/zero"}, Output: output}.Run(context.Background())

	if err != nil || output.size != 150000 {
		t.Errorf("got %d of 150000 bytes, %v", output.size, err)
	}

	// Stopping does not wait for a reader that is gone.
	_, nobody := io.Pipe()
	process, err := Program{Name: "yes", Output: nobody}.Start()
	expectError(t, err)
	time.Sleep(100 * time.Millisecond) // for it to write

	started := time.Now()

	if ended := process.Stop(); ended.Signal != "terminated" || time.Since(started) > 5*time.Second {
		t.Errorf("%+v after %s", ended, time.Since(started))
	}
}

// One that leaves the group gets away, but does not hold the call up.
func TestProgramThatLeavesTheGroup(t *testing.T) {
	for _, script := range []string{"sleep 5", "yes", "while sleep 0.05; do echo x; done"} {
		started := time.Now()
		ended, err := shell("setsid timeout 5 sh -c '" + script + "' & sleep 0.2; echo ended").Run(context.Background())

		if took := time.Since(started); err != nil || took > 3*time.Second || script != "yes" && !strings.Contains(ended.Output, "ended") {
			t.Errorf("%s: %v after %s", script, err, took)
		}
	}
}

// A language server or a browser is talked to while it runs.
func TestProgramStaysRunning(t *testing.T) {
	input, writeInput := io.Pipe()
	readOutput, output := io.Pipe()
	process, err := Program{Name: "cat", Input: input, Output: output}.Start()
	expectError(t, err)

	for number := range 3 {
		fmt.Fprintln(writeInput, number)
		var answer int

		if err := json.NewDecoder(readOutput).Decode(&answer); err != nil || answer != number {
			t.Error(answer, err)
		}
	}

	select {
	case <-process.Done():
		t.Error("it ended")
	default:
	}

	writeInput.Close()
	go io.Copy(io.Discard, readOutput)

	if ended := process.Ended(); ended.ExitCode != 0 || ended.Signal != "" {
		t.Errorf("%+v", ended)
	}
}

func TestProgramResult(t *testing.T) {
	good := Ended{Output: "fine\n"}.Result()

	if good.Outcome != "" || good.Measure != "exit 0" || good.Blocks[0].Text != "fine\n" {
		t.Errorf("%+v", good)
	}

	bad := Ended{ExitCode: -1, Signal: "killed", LeftOut: 5}.Result()

	if bad.Outcome != Failed || bad.Measure != "killed" || bad.Text != "" || len(bad.Blocks) > 0 || len(bad.NotCovered) != 1 {
		t.Errorf("%+v", bad)
	}
}

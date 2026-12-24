//go:build linux

package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultMaxOutput = 1 << 20

	// Shorter than the runner waits for a command that was stopped, so that
	// what the program wrote still gets into the result.
	defaultStopTime = time.Second

	// How long to read on, at most, once the program and its group are gone.
	// Only one that left the group can still write.
	lastOutputTime = 300 * time.Millisecond
)

// Program is another program to run. No shell is involved, so nothing in the
// arguments can run as a command of its own.
type Program struct {
	Name        string // looked up in PATH unless it is a path
	Arguments   []string
	Folder      string   // to run it in, also given to it as PWD; empty is the current one
	Environment []string // added to that of this program, as NAME=value

	Input io.Reader // without it, the program finds its input empty

	// Output gets the program's standard output, such as for one that
	// writes JSON. Without it, that is kept together with the errors. The
	// program has not ended before all of it is written, unless it is stopped,
	// so whoever reads the other end of a pipe reads all of it. It is not
	// closed: do that after Done.
	Output io.Writer

	// Watch also gets what is kept, as it comes. It must not block.
	Watch io.Writer

	MaxOutput int           // bytes kept, of the start and the end; 1 MB if 0
	StopTime  time.Duration // from asking it to stop to killing it; 1 second if 0
}

// Ended is how a program ended.
type Ended struct {
	Output   string // what was kept: errors, and standard output unless it went to Output
	LeftOut  int    // bytes missing from the middle of Output
	ExitCode int    // -1 when a signal ended it, or how it ended is not known
	Signal   string // such as "killed"
}

// Result is the output, and how the program ended as its measure, which the
// runner tells the model when it failed. A program that wrote nothing gives no
// text, so that a change that was stopped is not taken for half a result.
func (ended Ended) Result() Result {
	result := Result{Measure: ended.Signal}

	if ended.ExitCode >= 0 {
		result.Measure = fmt.Sprintf("exit %d", ended.ExitCode)
	}

	if ended.ExitCode != 0 {
		result.Outcome = Failed
	}

	if strings.TrimSpace(ended.Output) != "" {
		result.Blocks = []Block{{Kind: OutputBlock, Text: ended.Output}}
	}

	if ended.LeftOut > 0 {
		result.NotCovered = []Omission{{What: fmt.Sprintf("%d bytes in the middle of the output, which were not kept", ended.LeftOut)}}
	}

	return result
}

// Run runs the program to its end, and stops it when the context ends. It
// then returns what there is and the context's error. A program that fails is
// not an error: Ended says so.
func (program Program) Run(ctx context.Context) (Ended, error) {
	if ctx.Err() != nil {
		return Ended{ExitCode: -1}, ctx.Err()
	}

	process, err := program.Start()

	if err != nil {
		return Ended{ExitCode: -1}, err
	}

	select {
	case <-process.Done():
		return process.Ended(), nil
	case <-ctx.Done():
		return process.Stop(), ctx.Err()
	}
}

// Process is a program that runs. Stop it, or wait for Done.
type Process struct {
	id       int
	stopTime time.Duration
	stopping chan struct{}
	stopOnce sync.Once
	ended    chan struct{} // closed when the program and its group are gone
	done     chan struct{}
	kept     *ends
	state    *os.ProcessState
}

// Start starts the program and leaves it running, such as a browser or a
// language server.
//
// The program has a session and a process group of its own: it cannot type
// into the terminal, and what it started is stopped with it. Only a program
// that leaves the group on purpose gets away. The program itself is killed when
// this one ends, even in a crash.
func (program Program) Start() (*Process, error) {
	process := &Process{
		stopTime: cmp.Or(program.StopTime, defaultStopTime),
		stopping: make(chan struct{}),
		ended:    make(chan struct{}),
		done:     make(chan struct{}),
		kept:     &ends{most: cmp.Or(program.MaxOutput, defaultMaxOutput), watch: program.Watch},
	}

	started := make(chan error, 1)

	go process.run(program, started)

	if err := <-started; err != nil {
		return nil, startProblem(program, err)
	}

	return process, nil
}

func startProblem(program Program, err error) error {
	if program.Folder != "" {
		if info, statError := os.Stat(program.Folder); statError != nil || !info.IsDir() {
			return &Problem{What: "the folder " + program.Folder + " to run " + program.Name + " in does not exist", Next: "Use another folder"}
		}
	}

	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return &Problem{What: "the program " + program.Name + " is not installed", Next: "Do without it, and tell the user"}
	}

	return &Problem{What: fmt.Sprintf("the program %s could not be started: %v", program.Name, err), Next: "Do without it, and tell the user"}
}

// run starts the program and waits for its end.
func (process *Process) run(program Program, started chan<- error) {
	// Linux kills the program when the thread that started it ends, not only
	// when this whole program does. So the thread is kept until then.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	running := exec.Command(program.Name, program.Arguments...)
	running.Dir = program.Folder
	running.Env = append(running.Environ(), program.Environment...) // with PWD for the folder
	running.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}

	// The pipes are made here and not by exec, whose Wait would wait for
	// everything that holds them, before what is left can be killed.
	var pipes pipes
	defer pipes.close()

	readErrors, writeErrors := pipes.open()
	readOutput, writeOutput := readErrors, writeErrors

	if program.Output != nil {
		readOutput, writeOutput = pipes.open()
	}

	readInput, writeInput := (*os.File)(nil), (*os.File)(nil)

	if program.Input != nil {
		readInput, writeInput = pipes.open()
		running.Stdin = readInput
	}

	running.Stdout, running.Stderr = writeOutput, writeErrors
	err := pipes.err

	if err == nil {
		err = running.Start()
	}

	if err != nil {
		started <- err
		return
	}

	process.id = running.Process.Pid
	started <- nil

	// Only the program may hold these, or reading would never end.
	writeErrors.Close()
	writeOutput.Close()

	if program.Input != nil {
		readInput.Close()

		go func() {
			io.Copy(writeInput, program.Input)
			writeInput.Close()
		}()
	}

	var reading sync.WaitGroup

	errorsLeft := &lastReader{file: readErrors, ended: process.ended, wait: lastOutputTime}
	outputLeft := &lastReader{file: readOutput, ended: process.ended, wait: lastOutputTime}

	reading.Go(func() { io.Copy(process.kept, errorsLeft) })

	if program.Output != nil {
		reading.Go(func() {
			io.Copy(program.Output, outputLeft)
			io.Copy(io.Discard, outputLeft) // a full pipe would stop the program
		})
	}

	running.Wait()
	process.state = running.ProcessState
	process.signal(syscall.SIGKILL) // what it left running
	close(process.ended)
	readErrors.SetReadDeadline(time.Now().Add(lastOutputTime))
	readOutput.SetReadDeadline(time.Now().Add(lastOutputTime))

	read := make(chan struct{})

	go func() {
		reading.Wait()
		close(read)
	}()

	// The writer of the caller may take its time, or nobody may read what it
	// is given. Then only stopping ends the wait.
	select {
	case <-read:
	case <-process.stopping:
		select {
		case <-read:
		case <-time.After(lastOutputTime):
		}
	}

	close(process.done)
}

// Done is closed when the program and what it started are gone.
func (process *Process) Done() <-chan struct{} { return process.done }

// Ended waits for the program to end and says how it did.
func (process *Process) Ended() Ended {
	<-process.done

	ended := Ended{ExitCode: process.state.ExitCode()}
	ended.Output, ended.LeftOut = process.kept.text()

	// Without a state, the system did not say how it ended.
	if process.state == nil {
		return ended
	}

	if status, isKnown := process.state.Sys().(syscall.WaitStatus); isKnown && status.Signaled() {
		ended.Signal = status.Signal().String()
	}

	return ended
}

// Recent returns what the program wrote so far, such as to find the address
// it listens on.
func (process *Process) Recent() string {
	text, _ := process.kept.text()

	return text
}

// Stop asks the program to stop, and kills it when it does not.
func (process *Process) Stop() Ended {
	process.stopOnce.Do(func() { close(process.stopping) })
	process.signal(syscall.SIGTERM)

	select {
	case <-process.done:
	case <-time.After(process.stopTime):
		process.signal(syscall.SIGKILL)
	}

	return process.Ended()
}

// Kill ends the program and what it started without asking, and does not wait.
// Done tells when they are gone.
func (process *Process) Kill() {
	process.stopOnce.Do(func() { close(process.stopping) })
	process.signal(syscall.SIGKILL)
}

// signal reaches the whole group. Once that is gone, its number may belong to
// another program.
func (process *Process) signal(signal syscall.Signal) {
	select {
	case <-process.ended:
	default:
		syscall.Kill(-process.id, signal)
	}
}

// lastReader reads what a program writes, and does not wait long once it has
// ended.
type lastReader struct {
	file  *os.File
	ended <-chan struct{}
	wait  time.Duration // what is left of it, without the time writing takes
}

func (reader *lastReader) Read(data []byte) (int, error) {
	select {
	case <-reader.ended:
	default:
		return reader.file.Read(data)
	}

	if reader.wait <= 0 {
		return 0, io.EOF
	}

	started := time.Now()
	reader.file.SetReadDeadline(started.Add(reader.wait))
	count, err := reader.file.Read(data)
	reader.wait -= time.Since(started)

	return count, err
}

// pipes opens pipes and closes what is left of them at the end.
type pipes struct {
	files []*os.File
	err   error
}

func (pipes *pipes) open() (reader, writer *os.File) {
	reader, writer, err := os.Pipe()

	if err != nil {
		pipes.err = err
		return nil, nil
	}

	pipes.files = append(pipes.files, reader, writer)

	return reader, writer
}

func (pipes *pipes) close() {
	for _, file := range pipes.files {
		file.Close()
	}
}

// ends keeps the start and the end of what is written to it, so that a
// program that writes without end cannot fill the memory.
type ends struct {
	most  int
	watch io.Writer

	mutex sync.Mutex
	start []byte
	end   []byte
	left  int // bytes that are in neither
}

func (ends *ends) Write(data []byte) (int, error) {
	if ends.watch != nil {
		ends.watch.Write(data)
	}

	ends.mutex.Lock()
	defer ends.mutex.Unlock()

	size := len(data)
	fitting := min(ends.most/2-len(ends.start), len(data))
	ends.start = append(ends.start, data[:fitting]...)
	ends.end = append(ends.end, data[fitting:]...)

	// Cut only once it is twice as long, so that not every write moves it.
	if most := ends.most - ends.most/2; len(ends.end) > 2*most {
		ends.trim(most)
	}

	return size, nil
}

func (ends *ends) trim(most int) {
	if extra := len(ends.end) - most; extra > 0 {
		ends.left += extra
		ends.end = append(ends.end[:0], ends.end[extra:]...)
	}
}

func (ends *ends) text() (text string, leftOut int) {
	ends.mutex.Lock()
	defer ends.mutex.Unlock()

	ends.trim(ends.most - ends.most/2)

	if ends.left == 0 {
		return strings.ToValidUTF8(string(ends.start)+string(ends.end), "�"), 0
	}

	return strings.ToValidUTF8(fmt.Sprintf("%s\n[%d bytes were not kept]\n%s", ends.start, ends.left, ends.end), "�"), ends.left
}

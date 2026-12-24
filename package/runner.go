package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultLimit   = 7 * 1024 // bytes; some clients cut a result at 8 KB, in the middle
	NoLimit        = -1       // for a caller that takes a text of any size
	leastLimit     = 2000     // counts for any smaller one, which has no room for the notes that go with a part
	DefaultTimeout = 2 * time.Minute

	// How long a command that was told to stop may take to return what it
	// has. After that it is left behind.
	stopGrace = 2 * time.Second

	maxWarnings = 5
)

// Help is something the library does for small models. Each can be switched
// off, to measure whether it helps.
type Help string

const (
	Repairs     Help = "repairs"      // arguments with slips are accepted
	Advice      Help = "advice"       // errors say what to do next
	Pages       Help = "pages"        // a long result is shown in parts that say how to read on
	RepeatNotes Help = "repeat notes" // a call made again and again is pointed out
	SourceMarks Help = "source marks" // content from others is said not to be instructions
)

// Runner runs the commands of a program. Every call goes through one, from
// wherever it comes. It can run many calls at once.
type Runner struct {
	Commands Set
	Timeout  time.Duration // for a command without its own; 0 is DefaultTimeout
	Without  []Help        // what is switched off for models; an App has its own choice for people
	Log      *log.Logger   // for a command that crashed; nil is the standard one
}

// Caller is who makes a call. The zero Caller is a model of which nothing is
// known.
type Caller struct {
	Reader Reader
	Limit  int // the most bytes of text it takes, from 2000 on; 0 is DefaultLimit

	// Conversation remembers what was called and shown before. Each
	// conversation and each subagent needs its own. Without one, the rest of
	// a long result can only be read when the command embeds Paging.
	Conversation *Conversation

	Progress func(done, total float64, message string)                // nil when nobody is told
	Confirm  func(ctx context.Context, question string) (bool, error) // nil when nobody can be asked
}

// Output is what comes of a call.
type Output struct {
	Text    string // for the model
	Outcome Outcome
	Images  []Block // for a model that can see

	// For people, and for programs.
	Measure string // such as "lines 1–40 of 200", "exit 1" or "timed out"
	Result  Result // all of it, not only the part in Text
	Shown   []Span // the parts of Result that are in Text; empty when all of it is

	// Short can stand in for Text once an agent makes room. It only invites
	// the model to call again when that would change nothing.
	Short string

	// HasCrashed is for whoever looks after the command: it is a mistake in
	// it, and what it was is in the log.
	HasCrashed bool
}

// Display is what programs and people get of an output, as JSON.
type Display struct {
	// Shown says what the model saw of the text and the blocks, in their
	// order. It is empty when that is all of it, or when a cut display cannot
	// tell.
	Shown []Span `json:"shown,omitempty"`

	Outcome  Outcome  `json:"outcome"`
	Measure  string   `json:"measure,omitempty"`
	Short    string   `json:"short,omitempty"`
	Text     string   `json:"text,omitempty"` // the command's own words
	Warnings []string `json:"warnings,omitempty"`
	Blocks   []Block  `json:"blocks,omitempty"`
	Data     any      `json:"data,omitempty"`
	IsCut    bool     `json:"is_cut,omitempty"` // Cut left something out
}

// Span is a part of a block that the model was shown, from the first to the
// last line. Lines count from the block's FirstLine, or else from 1. The rows
// of a table and facts count as lines, and in a diff After goes on from Before.
// A block can have several spans, or none when nothing of it was shown.
type Span struct {
	Block int `json:"block"` // its place in Blocks, from 0, or -1 for the command's own words
	First int `json:"first"` // 0, as Last, when the model was told that nothing is there or matches
	Last  int `json:"last"`
}

// Display returns all of the result, not only the part the model saw.
func (output Output) Display() Display {
	return Display{
		Outcome: output.Outcome, Measure: output.Measure, Short: output.Short,
		Text: output.Result.Text, Warnings: output.Result.Warnings, Blocks: output.Result.Blocks, Data: output.Result.Data, Shown: output.Shown,
	}
}

// Cut returns a display that takes at most maxBytes as JSON, for whoever keeps
// or sends it. It leaves out what does not fit: the end of texts and tables,
// the middle of a program's output, and all of a diff, an image or Data.
// maxBytes should be a few thousand at least.
func (display Display) Cut(maxBytes int) Display {
	// The first check spares writing out what is far too large.
	if sizeOf(display.Text, display.Blocks, 0) <= maxBytes && jsonSize(display) <= maxBytes {
		return display
	}

	const fieldNames = 32 // for those that are not there yet

	cut := Display{Outcome: display.Outcome, IsCut: true}
	cut.Measure = cutToJSON(display.Measure, maxBytes/4, Cut)
	cut.Short = cutToJSON(display.Short, maxBytes/4, Cut)
	cut.Warnings, _ = fitting(display.Warnings, maxBytes/2-jsonSize(cut)-fieldNames)
	textRoom := maxBytes - jsonSize(cut) - fieldNames

	if len(display.Blocks) > 0 {
		textRoom = min(textRoom, maxBytes/4)
	}

	cut.Text = cutToJSON(display.Text, textRoom, Cut)
	room := maxBytes - jsonSize(cut) - fieldNames
	spansRoom := jsonSize(display.Shown)
	keepsSpans := len(display.Shown) > 0 && spansRoom <= room/4

	if keepsSpans {
		room -= spansRoom + fieldNames
	}

	places := map[int]int{-1: -1} // of the blocks, by where they were

	for index, whole := range display.Blocks {
		block, isFitting := whole.cut(room)

		if !isFitting {
			continue
		}

		// Without its middle, the lines have other numbers.
		if block.Kind == OutputBlock && len(block.Text) != len(whole.Text) {
			keepsSpans = false
		}

		places[index] = len(cut.Blocks)
		cut.Blocks = append(cut.Blocks, block)
		room -= jsonSize(block) + 1
	}

	if keepsSpans {
		for _, span := range display.Shown {
			if place, isKept := places[span.Block]; isKept {
				cut.Shown = append(cut.Shown, Span{Block: place, First: span.First, Last: span.Last})
			}
		}
	}

	if display.Data != nil && jsonSize(display.Data) <= room {
		cut.Data = display.Data
	}

	return cut
}

// cut returns as much of a block as fits. A part of a diff would show changes
// that were not made, and a part of an image shows nothing.
func (block Block) cut(room int) (Block, bool) {
	if sizeOf("", []Block{block}, 0) <= room && jsonSize(block) <= room {
		return block, true
	}

	if block.Kind == DiffBlock || block.Kind == ImageBlock {
		return Block{}, false
	}

	shown := block
	shown.Text, shown.Before, shown.After, shown.Rows, shown.Facts, shown.Data = "", "", "", nil, nil, nil

	const fieldNames = 32 // for "text", "rows" and "facts"
	room -= jsonSize(shown) + fieldNames

	if room <= 0 {
		return Block{}, false
	}

	cutText := Cut

	if block.Kind == OutputBlock {
		cutText = cutMiddle
	}

	shown.Text = cutToJSON(block.Text, room, cutText)
	room -= jsonSize(shown.Text)
	shown.Rows, room = fitting(block.Rows, room)
	shown.Facts, _ = fitting(block.Facts, room)

	return shown, true
}

// fitting returns the first items that fit, and the room that is left. They
// are copied, as a part of the list would keep all of it in memory.
func fitting[Item any](items []Item, room int) ([]Item, int) {
	for index, item := range items {
		size := jsonSize(item) + 1

		if size > room {
			return slices.Clone(items[:index]), room
		}

		room -= size
	}

	return items, room
}

// cutMiddle keeps more of the end, where a program says how it went.
func cutMiddle(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}

	room := max(maxBytes-len(cutNote(len(text)))-1, 0)
	start := characterStart(text, room/3)
	end := characterStart(text, min(len(text)-(room-start)+utf8.UTFMax-1, len(text)))

	return text[:start] + cutNote(end-start) + "\n" + text[end:]
}

// cutToJSON shortens a text until it fits as JSON, where some characters take
// more room.
func cutToJSON(text string, room int, cutText func(text string, maxBytes int) string) string {
	const tooLittle = 8 // bytes, which show nothing

	for limit := min(len(text), room); limit >= tooLittle || limit == len(text); {
		shown := cutText(text, limit)
		size := jsonSize(shown)

		if size <= room {
			return shown
		}

		limit = min(limit-1, limit*room/size)
	}

	return ""
}

// jsonSize is more than there is room for when a value cannot be written.
func jsonSize(value any) int {
	encoded, err := json.Marshal(value)

	if err != nil {
		return math.MaxInt / 2
	}

	return len(encoded)
}

// readRestName is the command that shows the rest of a result that cannot be
// had again by calling the same command.
const readRestName = "read_rest"

type readRestArguments struct {
	ID string `json:"id" min:"1" help:"The id the earlier result gave"`
	Paging
}

var readRest = New(Definition[readRestArguments]{
	Name:        readRestName,
	Description: "Read more of a result that was too long. Use it only with an id from an earlier result.",
	Effect:      Reads,
	Local:       true,
	Run: func(ctx context.Context, arguments readRestArguments) (Result, error) {
		if result, isFound := runningIn(ctx).caller.Conversation.savedResult(arguments.ID, ""); isFound {
			return result, nil
		}

		return Result{}, &Problem{What: "there is no saved result " + shorten(arguments.ID), Next: "Results are kept for a while only. If you still need it, look for the information again"}
	},
})

// Offered returns the commands the model should be offered: those of the
// program, and read_rest for long results when one of them does not embed
// Paging. It then panics when the program has a read_rest of its own.
func (runner *Runner) Offered() Set {
	needsRest := slices.ContainsFunc(runner.Commands.All(), func(offered Command) bool { return !offered.IsPaged })

	if !needsRest || runner.isWithout(Pages) {
		return runner.Commands
	}

	return NewSet(slices.Concat(runner.Commands.All(), []Command{readRest})...)
}

func (runner *Runner) isWithout(help Help) bool { return slices.Contains(runner.Without, help) }

// Prepare finds the command and checks the arguments, without running it.
// An agent that asks the user first shows them the Call. The error is always
// a *Problem. Unlike Call, it does not catch a crash in Describe or Subjects.
// Whoever checks paths takes them from the Call, as what the model sent may
// still be repaired, such as spaces around a path.
func (runner *Runner) Prepare(name string, rawArguments json.RawMessage) (Call, error) {
	call, err := runner.Offered().Prepare(name, rawArguments)

	if err == nil && runner.isWithout(Repairs) && (name != call.Command.Name || !isExact(call, rawArguments)) {
		return Call{}, &Problem{What: "the call does not match the schema of " + call.Command.Name, Next: "Send the arguments exactly as the schema says"}
	}

	return call, err
}

// isExact reports whether the arguments were sent as they are used.
func isExact(call Call, rawArguments json.RawMessage) bool {
	var sent, used map[string]any

	if len(bytes.TrimSpace(rawArguments)) > 0 && json.Unmarshal(rawArguments, &sent) != nil {
		return false
	}

	json.Unmarshal(call.Arguments, &used)

	for name, value := range sent {
		if usedValue, isUsed := used[name]; !isUsed || !reflect.DeepEqual(value, usedValue) {
			return false
		}
	}

	return len(call.Notes) == 0
}

// Call prepares a call and runs it. What goes wrong is in the output.
func (runner *Runner) Call(ctx context.Context, name string, rawArguments json.RawMessage, caller Caller) Output {
	call, hasCrashed, err := runner.prepareSafely(name, rawArguments)

	if err != nil {
		output := runner.refusal(err, caller)
		output.HasCrashed = hasCrashed

		return output
	}

	return runner.Run(ctx, call, caller)
}

// prepareSafely is Prepare for when a Describe or Subjects may crash.
func (runner *Runner) prepareSafely(name string, rawArguments json.RawMessage) (call Call, hasCrashed bool, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			runner.logCrash(name, failure)
			hasCrashed, err = true, crashed(NotRun)
		}
	}()

	call, err = runner.Prepare(name, rawArguments)

	return call, false, err
}

// Check says whether Run would refuse a call, with the command's own checks,
// where Seen works, and for a repeat that the conversation refuses. It is for
// an agent, before it asks the user. The error is always a *Problem. Run checks
// again, as things may change while the user decides.
//
// Do not call Run after a refusal, which would count as another attempt. A
// command must not call Confirm in its own checks, as it would ask twice.
func (runner *Runner) Check(ctx context.Context, call Call, caller Caller) error {
	conversation := caller.Conversation

	if repeat := conversation.repeatOf(call); repeat != "" && conversation.refusesRepeats {
		return &Problem{What: repeat, Next: afterRepeat}
	}

	if _, isSaved := conversation.savedPart(call); isSaved {
		return nil
	}

	// Running nothing after the checks changes nothing.
	checked := call
	checked.Command.Effect = Reads
	checked.run = func(context.Context) (Result, error) { return Result{}, nil }

	if _, err := runner.execute(ctx, &running{caller: caller, call: checked}); err != nil {
		conversation.record(call, NotRun)
		return problemOf(err)
	}

	return nil
}

// Run runs a call, with the command's own checks before it.
func (runner *Runner) Run(ctx context.Context, call Call, caller Caller) Output {
	conversation := caller.Conversation
	repeat := conversation.repeatOf(call)

	if repeat != "" && conversation.refusesRepeats {
		return runner.refusal(&Problem{What: repeat, Next: afterRepeat}, caller)
	}

	state := &running{caller: caller, call: call}
	result, isSaved := conversation.savedPart(call)

	if !isSaved {
		var err error
		result, err = runner.execute(ctx, state)

		if err != nil {
			result = runner.withProblem(result, err, caller)
			call = withoutPaging(call, result)
		}
	}

	result.Outcome = cmp.Or(result.Outcome, Succeeded)
	conversation.record(call, result.Outcome)

	output := runner.write(call, result, caller, repeat)
	output.HasCrashed = state.hasCrashed

	return output
}

// refusal is the output of a call that did not run.
func (runner *Runner) refusal(err error, caller Caller) Output {
	result := runner.withProblem(Result{Outcome: NotRun}, err, caller)

	return Output{Text: Cut(result.Text, limitOf(caller)), Outcome: NotRun, Measure: result.Measure, Result: result, Short: result.Short}
}

func problemOf(err error) *Problem {
	var problem *Problem

	if errors.As(err, &problem) {
		return problem
	}

	return &Problem{What: err.Error(), Next: "Try other arguments, or do without it"}
}

// withProblem puts an error at the start of what the command returned.
func (runner *Runner) withProblem(result Result, err error, caller Caller) Result {
	problem := problemOf(err)

	if runner.isWithout(Advice) {
		problem = &Problem{What: problem.What}
	}

	result.Outcome = cmp.Or(result.Outcome, Failed)
	result.Measure = cmp.Or(result.Measure, shorten(oneLine(problem.What)))
	message := "Error: " + caller.Reader.Problem(problem)
	result.Short = Cut(strings.SplitN(message, "\n", 2)[0], maxWarning)

	if result.Text != "" {
		message += "\n" + result.Text
	}

	result.Text = message
	result.hasProblem = true

	return result
}

// ----------------------------------------------------------------- Running

// running is a call that runs, for the functions a command calls.
type running struct {
	caller Caller
	call   Call
	clock  *clock

	hasCrashed bool
}

type runningKey struct{}

func runningIn(ctx context.Context) *running {
	if state, isRunning := ctx.Value(runningKey{}).(*running); isRunning {
		return state
	}

	return &running{}
}

var errTimedOut = errors.New("timed out")

type answer struct {
	result     Result
	err        error
	hasCrashed bool
}

// execute runs the checks and the command, and stops waiting for it when its
// time is over or the caller gives up.
func (runner *Runner) execute(ctx context.Context, state *running) (Result, error) {
	call := state.call
	timeout := cmp.Or(call.Command.Timeout, runner.Timeout, DefaultTimeout)
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	state.clock = startClock(timeout, func() { stop(errTimedOut) })
	defer state.clock.pause()

	ctx = context.WithValue(ctx, runningKey{}, state)
	answers := make(chan answer, 1)

	go func() {
		outcome := NotRun

		defer func() {
			if failure := recover(); failure != nil {
				runner.logCrash(call.Key(), failure)
				answers <- answer{result: Result{Outcome: outcome}, err: crashed(outcome), hasCrashed: true}
			}
		}()

		// Not every check watches the context.
		if err := cmp.Or(call.Check(ctx), ctx.Err()); err != nil {
			answers <- answer{result: Result{Outcome: NotRun}, err: err}
			return
		}

		outcome = Failed

		if call.Command.Effect != Reads {
			outcome = Unsure
		}

		result, err := call.Run(ctx)
		answers <- answer{result: result, err: err}
	}()

	var given answer

	select {
	case given = <-answers:
	case <-ctx.Done():
		select {
		case given = <-answers:
		case <-time.After(stopGrace):
			given.err = ctx.Err()
		}
	}

	state.hasCrashed = given.hasCrashed

	if given.err == nil || ctx.Err() == nil {
		return given.result, given.err
	}

	return stopped(ctx, call, timeout, given.result)
}

func (runner *Runner) logCrash(call string, failure any) {
	cmp.Or(runner.Log, log.Default()).Printf("%s crashed: %v\n%s", call, failure, debug.Stack())
}

func crashed(outcome Outcome) error {
	problem := &Problem{What: "the command crashed, which is a mistake in it and not in your call", Next: "Do without it, and tell the user"}

	if outcome == Unsure {
		problem.Next = "It may have made a part of its change: check the current state, and tell the user"
	}

	return problem
}

// stopped says what became of a call that did not finish. That a change may
// have been made all the same is what a model would not think of.
func stopped(ctx context.Context, call Call, timeout time.Duration, result Result) (Result, error) {
	what, measure := "the call was stopped before it finished", "stopped"
	next := "Do not call it again unless the user asks"

	if errors.Is(context.Cause(ctx), errTimedOut) {
		what, measure = fmt.Sprintf("the call was stopped after %s, before it finished", timeout), "timed out"
		next = "Ask for less at a time"
	}

	if result.Outcome == NotRun {
		return Result{Outcome: NotRun, Measure: measure}, &Problem{What: what, Next: next}
	}

	if call.Command.Effect != Reads {
		what += ". It may have made its change all the same"
		next = "Check the current state before you call it again"
	}

	result.Measure = measure

	if result.Text != "" || len(result.Blocks) > 0 {
		result.Outcome = Partial
		result.Warnings = slices.Insert(slices.Clone(result.Warnings), 0, what+", so this is not all. "+next)

		return result, nil
	}

	result.Outcome = Failed

	if call.Command.Effect != Reads {
		result.Outcome = Unsure
	}

	return result, &Problem{What: what, Next: next}
}

// Progress tells whoever watches how far a command is. total is 0 when it is
// not known. It does nothing when one of them is infinite or not a number.
func Progress(ctx context.Context, done, total float64, message string) {
	// Dividing by a size of 0 gives these, and JSON cannot hold them.
	isNumber := !math.IsNaN(done+total) && !math.IsInf(done+total, 0)

	if tell := runningIn(ctx).caller.Progress; tell != nil && isNumber {
		tell(done, total, message)
	}
}

// Confirm asks the user whether to go on. The time they take does not count.
// The error, for when nobody can be asked, is one to return.
func Confirm(ctx context.Context, question string) (bool, error) {
	state := runningIn(ctx)

	if state.caller.Confirm == nil {
		return false, &Problem{What: "the user has to agree first, and cannot be asked from here", Next: "Tell the user what you want to do: " + question}
	}

	if state.clock != nil {
		state.clock.pause()
		defer state.clock.resume()
	}

	return state.caller.Confirm(ctx, printable(question))
}

// ----------------------------------------------------------------- Writing

func limitOf(caller Caller) int {
	switch {
	case caller.Limit == 0:
		return DefaultLimit
	case caller.Limit < 0:
		return math.MaxInt
	}

	return max(caller.Limit, leastLimit)
}

// Write makes the output of a result that is there already, for another
// caller: an agent that keeps the Result of a call can show more or less of
// it later.
func (runner *Runner) Write(call Call, result Result, caller Caller) Output {
	return runner.write(withoutPaging(call, result), result, caller, "")
}

// withoutPaging takes offset and find off a call that got an error, as they are
// not about its text. Run does not use it on a saved result, or a long error
// could not be read on.
func withoutPaging(call Call, result Result) Call {
	if result.hasProblem && len(result.Blocks) == 0 {
		call.paging = Paging{}
	}

	return call
}

// write makes the output of a result: what the model must know about all of
// it, the part that fits, and what to do next.
func (runner *Runner) write(call Call, result Result, caller Caller, repeat string) Output {
	limit := limitOf(caller)
	output := Output{Outcome: result.Outcome, Measure: result.Measure, Result: result}

	for _, block := range result.Blocks {
		if block.Kind == ImageBlock {
			output.Images = append(output.Images, block)
		}
	}

	find := strings.TrimSpace(call.paging.Find)
	written := newDocument(result, find, !runner.isWithout(SourceMarks), caller.Reader.Terminal)
	before, after := runner.around(call, result, caller, written, repeat)

	// With these the smallest limit still has room for a whole line of
	// content. What is cut must not lose its end of line.
	before, after = cutLines(before, limit/4), cutLines(after, limit/8)
	room := limit - len(before) - len(after)

	shown, finding, err := runner.choosePage(call, written, find, room, caller, result)

	if err != nil {
		return runner.refusal(err, caller)
	}

	output.Shown = written.spansOf(shown)
	text := strings.TrimSuffix(before+finding+shown.text+after, "\n")
	output.Text = strings.ToValidUTF8(Cut(text, limit), "?")

	if output.Measure == "" && len(result.Blocks) > 0 {
		output.Measure = written.measure(shown)
	}

	output.Short = shortOf(call, result, output)

	return output
}

func note(text string) string {
	if text == "" {
		return ""
	}

	return "[note: " + strings.TrimSuffix(oneLine(text), ".") + ".]\n"
}

// around writes what goes before and after the content.
func (runner *Runner) around(call Call, result Result, caller Caller, written document, repeat string) (before, after string) {
	for _, repair := range call.Notes {
		before += note(repair)
	}

	if repeat != "" && !runner.isWithout(RepeatNotes) {
		before += note(repeat + ". " + afterRepeat)
	}

	for _, warning := range result.Warnings[:min(len(result.Warnings), maxWarnings)] {
		before += "Warning: " + Cut(sentence(oneLine(warning)), maxWarning) + "\n"
	}

	if hidden := len(result.Warnings) - maxWarnings; hidden > 0 {
		before += fmt.Sprintf("Warning: and %d more like these.\n", hidden)
	}

	if !result.hasProblem {
		switch result.Outcome {
		case Failed:
			before += "This failed" + strings.TrimSuffix(": "+oneLine(result.Measure), ": ") + ".\n"
		case Partial:
			if len(result.Warnings) == 0 {
				before += "This is only a part of the result.\n"
			}
		case NotRun:
			if result.Text == "" && len(result.Blocks) == 0 {
				before += "This was not done.\n"
			}
		case Unsure:
			before += "It is not known whether this was done. Check before you do it again.\n"
		}
	}

	for _, remark := range written.notes {
		before += note(remark)
	}

	if result.Text == "" && len(result.Blocks) == 0 && result.Outcome == Succeeded {
		if call.Command.Effect == Reads {
			after += "Nothing was found.\n"
		} else {
			after += "Done. The command did not say more.\n"
		}
	}

	var omissions []string

	for _, omission := range result.NotCovered {
		text := oneLine(omission.What)

		if omission.With != nil {
			text += fmt.Sprintf(" (%s includes them)", caller.Reader.argument(*omission.With))
		}

		omissions = append(omissions, text)
	}

	if len(omissions) > 0 {
		after += note("not looked at: " + strings.Join(omissions, "; "))
	}

	if !runner.isWithout(Advice) {
		for _, step := range result.Next {
			if text := caller.Reader.Step(step); text != "" {
				after += oneLine(text) + "\n"
			}
		}
	}

	return before, after
}

// shortOf writes the line that can stand in for the output later.
func shortOf(call Call, result Result, output Output) string {
	text := oneLine(result.Short)

	if text == "" {
		text = strings.TrimSuffix(call.Command.Name+" "+oneLine(call.Description.Summary), " ")
		text += " (" + string(result.Outcome)

		if output.Measure != "" {
			text += ", " + oneLine(output.Measure)
		}

		text += ")"

		// What a change reported is the record of it.
		if call.Command.Effect != Reads && result.Text != "" {
			text += ": " + oneLine(strings.SplitN(result.Text, "\n", 2)[0])
		}
	}

	text = Cut(text, maxWarning)

	if call.Command.Effect == Reads && call.Command.Name != readRestName && result.Outcome != Failed {
		text = sentence(text) + " Call it again if you need it."
	}

	return text
}

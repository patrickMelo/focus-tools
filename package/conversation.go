package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// A call is a repeat once the same one was made this often to no use.
	maxSameCalls = 2

	// Results kept for reading on. An old one may no longer be true.
	maxSaved      = 16
	maxSavedBytes = 32 << 20 // together; the newest is kept whatever its size
	maxSavedAge   = 10 * time.Minute
)

// Conversation is what one model was told and shown so far. A nil one
// remembers nothing.
type Conversation struct {
	refusesRepeats bool
	onlySaves      bool

	mutex    sync.Mutex
	failures map[fingerprint]int // by call: how often it failed with nothing changed since
	looks    map[fingerprint]int // by call: how often it was answered with nothing changed since
	lastCall fingerprint
	inARow   int
	saved    []savedResult // oldest first
	lastID   int
	seen     map[string]seenVersion
}

// fingerprint stands for the Key of a call, which can hold a whole file.
type fingerprint [sha256.Size]byte

func fingerprintOf(callKey string) fingerprint { return sha256.Sum256([]byte(callKey)) }

type savedResult struct {
	id      string // for read_rest, which reads what was: empty for the others
	content string // what a call that can be made again is of
	result  Result
	size    int
	savedAt time.Time
}

type seenVersion struct {
	version string
	call    fingerprint
}

// NewConversation starts one. Whoever knows what the model still has, as an
// agent does, can have repeated calls refused. An MCP server does not know,
// and points them out in the result instead.
func NewConversation(refusesRepeats bool) *Conversation {
	conversation := &Conversation{refusesRepeats: refusesRepeats, seen: map[string]seenVersion{}}
	conversation.NewTurn()

	return conversation
}

// NewSavedResults starts one that only keeps results to read on from. It is
// for a server whose callers may be many conversations it cannot tell apart:
// what one of them saw or repeated says nothing about another.
func NewSavedResults() *Conversation {
	conversation := NewConversation(false)
	conversation.onlySaves = true

	return conversation
}

// NewTurn forgets the repeats, as the user said something new.
func (conversation *Conversation) NewTurn() {
	if conversation == nil {
		return
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	conversation.failures, conversation.looks = map[fingerprint]int{}, map[fingerprint]int{}
	conversation.lastCall, conversation.inARow = fingerprint{}, 0
}

// Changed notes that something outside the runner may have changed what
// commands show, such as a tool an agent runs in another way. The model may
// then make the same calls again, and gets new results. What it saw stays
// noted, as Seen tells the version.
func (conversation *Conversation) Changed() {
	if conversation == nil {
		return
	}

	conversation.NewTurn()

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	conversation.dropRepeatable()
}

// dropRepeatable drops the saved results of calls that can be made again. The
// others are for read_rest, which shows what was.
func (conversation *Conversation) dropRepeatable() {
	conversation.saved = slices.DeleteFunc(conversation.saved, func(kept savedResult) bool { return kept.id == "" })
}

// Forget is for results the model no longer has, by the Key of their calls,
// or for all of them without any: it may ask for them again, and has not seen
// what they showed.
func (conversation *Conversation) Forget(callKeys ...string) {
	if conversation == nil {
		return
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	var forgotten []fingerprint

	for _, callKey := range callKeys {
		forgotten = append(forgotten, fingerprintOf(callKey))
	}

	isGone := func(key fingerprint) bool { return len(callKeys) == 0 || slices.Contains(forgotten, key) }

	for key := range conversation.looks {
		if isGone(key) {
			delete(conversation.looks, key)
		}
	}

	for thing, shown := range conversation.seen {
		if isGone(shown.call) {
			delete(conversation.seen, thing)
		}
	}

	if isGone(conversation.lastCall) {
		conversation.lastCall, conversation.inARow = fingerprint{}, 0
	}
}

// What to do instead of a repeated call. Told only that nothing changed, a
// model that waits for something goes on calling.
const afterRepeat = "Answer now with what you have, even if it is not done or not found, or change the arguments"

// repeatOf says how often a call was made to no use, or nothing when it is
// worth making.
func (conversation *Conversation) repeatOf(call Call) string {
	if conversation == nil || conversation.onlySaves || call.Command.Polls {
		return ""
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	key := fingerprintOf(call.Key())

	switch {
	case conversation.failures[key] >= maxSameCalls:
		return fmt.Sprintf("this exact call already failed %d times, and nothing changed since", conversation.failures[key])
	case conversation.looks[key] >= maxSameCalls:
		return fmt.Sprintf("this exact call was already answered %d times, and nothing changed since", conversation.looks[key])
	case conversation.lastCall == key && conversation.inARow >= maxSameCalls:
		return fmt.Sprintf("this exact call was already made %d times in a row", conversation.inARow)
	}

	return ""
}

// record notes how a call ended.
func (conversation *Conversation) record(call Call, outcome Outcome) {
	if conversation == nil {
		return
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	isChange := outcome != NotRun && call.Command.Effect != Reads

	// What was seen may be different now, even when the command failed, as
	// it may have stopped halfway.
	if isChange {
		clear(conversation.looks)
		conversation.dropRepeatable()
	}

	// Nobody asks this one about repeats, and it lasts as long as a server.
	if conversation.onlySaves {
		return
	}

	key := fingerprintOf(call.Key())

	if key == conversation.lastCall {
		conversation.inARow++
	} else {
		conversation.lastCall, conversation.inARow = key, 1
	}

	switch {
	case outcome == NotRun:
	case outcome == Failed:
		conversation.failures[key]++
	case isChange:
		clear(conversation.failures) // what failed may work now
	default:
		conversation.looks[key]++
	}
}

func (conversation *Conversation) nextID() string {
	// Where many conversations share this, none may guess the id of another.
	if conversation.onlySaves {
		return "r" + strings.ToLower(rand.Text()[:8])
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	conversation.lastID++

	return fmt.Sprintf("r%d", conversation.lastID)
}

// save keeps a result to read on from, under the id or what it is of.
func (conversation *Conversation) save(call Call, id string, result Result) {
	if conversation == nil || call.Command.Name == readRestName {
		return
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	result.Data = nil // its size is not known, and the first page had it

	const perText = 16 // Go keeps a pointer and a length for each

	added := savedResult{id: id, result: result, size: sizeOf(result.Text, result.Blocks, perText), savedAt: time.Now()}

	if id == "" {
		added.content = call.content
		conversation.saved = slices.DeleteFunc(conversation.saved, func(kept savedResult) bool { return kept.content == call.content })
	}

	conversation.saved = append(conversation.saved, added)

	total := 0

	for _, kept := range conversation.saved {
		total += kept.size
	}

	for len(conversation.saved) > maxSaved || total > maxSavedBytes && len(conversation.saved) > 1 {
		total -= conversation.saved[0].size
		conversation.saved = slices.Delete(conversation.saved, 0, 1)
	}
}

// sizeOf is about how many bytes the content takes, with perText more for each
// value in a table.
func sizeOf(text string, blocks []Block, perText int) int {
	size := len(text)

	for _, block := range blocks {
		size += len(block.Text) + len(block.Before) + len(block.After) + len(block.Data)

		for _, row := range block.Rows {
			for _, value := range row {
				size += perText + len(value)
			}
		}

		for _, fact := range block.Facts {
			size += len(fact.Name) + len(fact.Value) + len(fact.Why)
		}
	}

	return size
}

// savedResult returns the one with an id, or the one of a call that can be
// made again, unless that is old.
func (conversation *Conversation) savedResult(id, content string) (Result, bool) {
	if conversation == nil {
		return Result{}, false
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	for _, kept := range conversation.saved {
		if kept.id == id && kept.content == content && (id != "" || time.Since(kept.savedAt) < maxSavedAge) {
			return kept.result, true
		}
	}

	return Result{}, false
}

// savedPart returns what an earlier part of the same result came from, so that
// they fit together. A call for the start gets a new result.
func (conversation *Conversation) savedPart(call Call) (Result, bool) {
	if call.paging.Offset <= 1 {
		return Result{}, false
	}

	return conversation.savedResult("", call.content)
}

// Saw notes that the model was shown a thing, such as a file, as it was at a
// version, such as the time it changed. A command that changes the thing can
// then check with Seen that the model knows what it changes.
func Saw(ctx context.Context, thing, version string) {
	state := runningIn(ctx)
	conversation := state.caller.Conversation

	if conversation == nil || conversation.onlySaves {
		return
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	conversation.seen[thing] = seenVersion{version: version, call: fingerprintOf(state.call.Key())}
}

// Seen returns the version of a thing the model was last shown. isKnown is
// false when nobody keeps track, and the check cannot be made.
func Seen(ctx context.Context, thing string) (version string, isSeen, isKnown bool) {
	conversation := runningIn(ctx).caller.Conversation

	if conversation == nil || conversation.onlySaves {
		return "", false, false
	}

	conversation.mutex.Lock()
	defer conversation.mutex.Unlock()

	shown, isSeen := conversation.seen[thing]

	return shown.version, isSeen, true
}

// clock counts the time a command takes, without the time it waits for the
// user.
type clock struct {
	mutex   sync.Mutex
	timer   *time.Timer
	left    time.Duration
	started time.Time
	pauses  int
	onEnd   func()
}

func startClock(limit time.Duration, onEnd func()) *clock {
	return &clock{timer: time.AfterFunc(limit, onEnd), left: limit, started: time.Now(), onEnd: onEnd}
}

func (clock *clock) pause() {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()

	if clock.pauses++; clock.pauses == 1 {
		clock.timer.Stop()
		clock.left -= time.Since(clock.started)
	}
}

func (clock *clock) resume() {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()

	if clock.pauses--; clock.pauses == 0 {
		clock.started = time.Now()
		clock.timer = time.AfterFunc(max(clock.left, 0), clock.onEnd)
	}
}

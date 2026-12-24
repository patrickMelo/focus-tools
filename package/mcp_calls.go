package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"
)

// request is one tools/call that has no answer yet.
type request struct {
	id       json.RawMessage
	ctx      context.Context // ends when the client cancels it
	cancel   context.CancelFunc
	isModern bool

	token        json.RawMessage // for progress; nil when the client wants none
	progress     float64
	lastProgress time.Time
}

// job is a command that runs. It can outlive its request: without a
// handshake, a question to the user ends the request, and the client makes
// another one with the answer.
type job struct {
	ctx       context.Context
	cancel    context.CancelFunc
	name      string
	arguments json.RawMessage
	questions chan question
	outputs   chan Output

	mutex   sync.Mutex
	request *request // the one to answer now; nil while the user is asked
	pending question
	resumed func() // ends the time the pending question waits
}

type question struct {
	text   string
	answer chan bool
}

func (client *connection) startCall(id json.RawMessage, given parameters, isModern, canAsk bool) {
	ctx, cancel := context.WithCancel(client.ctx)
	current := &request{id: id, ctx: ctx, cancel: cancel, isModern: isModern, progress: -1}

	if token := given.Meta["progressToken"]; len(token) > 0 && string(token) != "null" {
		current.token = token
	}

	client.mutex.Lock()
	_, isTaken := client.requests[string(id)]

	if !isTaken {
		client.requests[string(id)] = current
	}

	client.mutex.Unlock()

	if isTaken {
		cancel()
		client.fail(id, invalidRequest, "a request with this id is still running", nil)

		return
	}

	client.calls.Go(func() {
		defer client.finish(current)

		client.serveCall(current, given, canAsk)
	})
}

func (client *connection) finish(current *request) {
	current.cancel()

	client.mutex.Lock()
	defer client.mutex.Unlock()

	delete(client.requests, string(current.id))
}

func (client *connection) cancel(id json.RawMessage) {
	client.mutex.Lock()
	defer client.mutex.Unlock()

	if current := client.requests[string(id)]; current != nil {
		current.cancel()
	}
}

func (client *connection) serveCall(current *request, given parameters, canAsk bool) {
	// One that is paused for the user has no place, or questions without an
	// answer could keep all others waiting.
	select {
	case client.places <- struct{}{}:
		defer func() { <-client.places }()
	case <-current.ctx.Done():
		return
	}

	var running *job

	if given.RequestState == "" {
		running = client.startJob(current, given, canAsk)
	} else if running = client.resume(current, given); running == nil {
		return
	}

	select {
	case <-current.ctx.Done():
		running.cancel()

		// The client does not want an answer any more, but the call should
		// be over before the server is.
		<-running.outputs

	case output := <-running.outputs:
		running.detach()
		running.cancel()

		if current.ctx.Err() == nil {
			client.answer(current.id, current.isModern, resultOf(output))
		}

	case asked := <-running.questions:
		running.detach()
		client.pause(current, running, asked)
	}
}

func (client *connection) startJob(current *request, given parameters, canAsk bool) *job {
	ctx, cancel := context.WithCancel(client.ctx)
	running := &job{
		ctx: ctx, cancel: cancel, name: given.Name, arguments: given.Arguments,
		questions: make(chan question), outputs: make(chan Output, 1), request: current,
	}

	client.mutex.Lock()
	caller := Caller{Limit: client.server.Limit, Conversation: client.conversation}
	client.mutex.Unlock()

	if current.isModern {
		caller.Conversation = client.saved
	}

	caller.Progress = func(done, total float64, text string) { client.tellProgress(running, done, total, text) }

	switch {
	case canAsk && current.isModern:
		caller.Confirm = running.ask
	case canAsk:
		caller.Confirm = client.askLegacy
	}

	go func() { running.outputs <- client.server.Runner.Call(ctx, given.Name, given.Arguments, caller) }()

	return running
}

func (running *job) detach() {
	running.mutex.Lock()
	defer running.mutex.Unlock()

	running.request = nil
}

// resultOf leaves the images out of what is for people, as they are there
// already.
func resultOf(output Output) object {
	content := []object{{"type": "text", "text": output.Text}}

	for _, image := range output.Images {
		content = append(content, object{"type": "image", "data": image.Data, "mimeType": image.Type})
	}

	display := output.Display()
	display.Data = nil // it may be anything, and of any size
	display.Blocks = slices.Clone(display.Blocks)

	for index := range display.Blocks {
		display.Blocks[index].Data = nil
	}

	if encoded, err := json.Marshal(display); err != nil || len(encoded) > maxDisplayBytes {
		display.Blocks, display.Text = nil, Cut(display.Text, maxDisplayBytes/4)
	}

	isError := output.Outcome == Failed || output.Outcome == NotRun || output.Outcome == Unsure

	return object{"content": content, "isError": isError, "_meta": object{MetaPrefix + "result": display}}
}

func (client *connection) tellProgress(running *job, done, total float64, text string) {
	running.mutex.Lock()
	defer running.mutex.Unlock()

	current := running.request

	// It must grow each time, and nobody can follow more than a few a
	// second.
	if current == nil || current.token == nil || current.ctx.Err() != nil || done <= current.progress || time.Since(current.lastProgress) < progressInterval {
		return
	}

	current.progress, current.lastProgress = done, time.Now()
	told := object{"progressToken": current.token, "progress": done}

	if total > 0 {
		told["total"] = total
	}

	if text != "" {
		told["message"] = text
	}

	client.write(object{"method": "notifications/progress", "params": told})
}

// ---------------------------------------------------------- Asking the user

// confirmation is a question whose only answers are yes and no, which the
// client's own buttons give.
func confirmation(text string) object {
	return object{"mode": "form", "message": text, "requestedSchema": object{"type": "object", "properties": object{}}}
}

func isAccepted(response json.RawMessage) bool {
	var given struct {
		Action string `json:"action"`
	}

	return json.Unmarshal(response, &given) == nil && given.Action == "accept"
}

// ask hands the question to the request that waits for the job.
func (running *job) ask(ctx context.Context, text string) (bool, error) {
	asked := question{text: text, answer: make(chan bool, 1)}

	select {
	case running.questions <- asked:
	case <-ctx.Done():
		return false, ctx.Err()
	}

	select {
	case isAgreed := <-asked.answer:
		return isAgreed, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

const confirmKey = "confirm"

// pause answers the request with the question. The command waits meanwhile,
// under a state that nobody can guess and that works once.
func (client *connection) pause(current *request, running *job, asked question) {
	state := rand.Text()

	// It ends with the job too, or the timer would keep the connection in
	// memory after it has closed.
	waiting, stop := context.WithTimeout(running.ctx, questionTimeout)
	running.pending, running.resumed = asked, stop

	client.mutex.Lock()
	client.paused[state] = running
	client.mutex.Unlock()

	giveUp := func() {
		if left := client.takePaused(state); left != nil {
			left.cancel()
		}
	}

	context.AfterFunc(waiting, giveUp)

	if current.ctx.Err() != nil {
		giveUp()
		return
	}

	client.answer(current.id, true, object{
		"resultType":    "input_required",
		"inputRequests": object{confirmKey: object{"method": "elicitation/create", "params": confirmation(asked.text)}},
		"requestState":  state,
	})
}

func (client *connection) takePaused(state string) *job {
	client.mutex.Lock()
	defer client.mutex.Unlock()

	running := client.paused[state]
	delete(client.paused, state)

	return running
}

// resume gives the paused job the user's answer, and the new request to
// answer. It is nil when there is no such job, or no answer.
func (client *connection) resume(current *request, given parameters) *job {
	running := client.takePaused(given.RequestState)

	if running != nil {
		running.resumed()
	}

	// An answer to one call must not agree to another.
	if running != nil && (running.name != given.Name || !isSameJSON(running.arguments, given.Arguments)) {
		running.cancel()
		running = nil
	}

	if running == nil {
		client.answer(current.id, true, resultOf(Output{
			Outcome: NotRun,
			Text:    "Error: the question this answers is no longer open, so nothing was done. Call the tool again without an answer.",
		}))

		return nil
	}

	response, isAnswered := given.InputResponses[confirmKey]

	if !isAnswered {
		client.pause(current, running, running.pending)
		return nil
	}

	running.mutex.Lock()
	running.request = current
	running.mutex.Unlock()

	running.pending.answer <- isAccepted(response)

	return running
}

func isSameJSON(first, second json.RawMessage) bool {
	var firstValue, secondValue any

	json.Unmarshal(first, &firstValue)
	json.Unmarshal(second, &secondValue)

	return reflect.DeepEqual(firstValue, secondValue)
}

// askLegacy sends the client a request of the server's own, as versions with
// a handshake do.
func (client *connection) askLegacy(ctx context.Context, text string) (bool, error) {
	answer := make(chan bool, 1)

	client.mutex.Lock()
	client.lastAsked++
	id := fmt.Sprintf(`"ask-%d"`, client.lastAsked)
	client.asked[id] = answer
	client.mutex.Unlock()

	defer func() {
		client.mutex.Lock()
		defer client.mutex.Unlock()

		delete(client.asked, id)
	}()

	params := confirmation(text)
	delete(params, "mode") // forms are all there was before 2025-11-25
	client.write(object{"id": json.RawMessage(id), "method": "elicitation/create", "params": params})

	select {
	case isAgreed := <-answer:
		return isAgreed, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(questionTimeout):
		return false, &Problem{What: "the user was asked to confirm and did not answer", Next: "Do not call it again before they do"}
	}
}

// userAnswered passes on the client's response, when there is a question it
// is for. An error counts as no.
func (client *connection) userAnswered(received message) bool {
	client.mutex.Lock()
	defer client.mutex.Unlock()

	answer, isAsked := client.asked[string(received.ID)]

	if isAsked {
		answer <- isAccepted(received.Result)
		delete(client.asked, string(received.ID))
	}

	return isAsked
}

package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// The server speaks the version of MCP without a handshake, and the older ones
// with it. Of the protocol it has what tools need: listing and calling them,
// cancellation, progress, images, and asking the user to confirm.
const modernVersion = "2026-07-28"

// Versions that start with a handshake, newest first. 2025-03-26 is left
// out, as it has batches; who asks for it gets the one before.
var legacyVersions = []string{"2025-11-25", "2025-06-18", "2024-11-05"}

// MetaPrefix starts the names of what this library adds to tools and results
// for clients that know it: "subjects", a ToolSubjects, and "result", a
// Display. They are in _meta, which is not shown to the model.
const MetaPrefix = "io.github.patrickmelo.focus-tools/"

const (
	protocolPrefix = "io.modelcontextprotocol/"

	maxMessageBytes  = 16 << 20
	maxDisplayBytes  = 256 << 10 // of the result for people; the model's text has its own limit
	toolsMaxAge      = 5 * time.Minute
	progressInterval = 100 * time.Millisecond

	// More have to wait, as each may run a program or read many files.
	maxCallsAtOnce = 16

	// How long a question waits for the user, with its command paused.
	questionTimeout = 10 * time.Minute

	// How long running calls have to finish once the client is gone.
	closingTime = time.Second

	// When the server stops waiting for them. It is longer than the runner
	// waits for a command that was stopped.
	givingUpTime = 4 * time.Second
)

// Error codes of JSON-RPC and MCP.
const (
	parseError         = -32700
	invalidRequest     = -32600
	methodNotFound     = -32601
	invalidParams      = -32602
	unsupportedVersion = -32022
)

// Server offers the commands of a runner.
type Server struct {
	Name         string
	Version      string
	Instructions string // for the model, about all of the tools; optional, and it reads them with every request
	Runner       *Runner

	// Limit is the most bytes of text in a result, as in Caller. The client
	// cannot say what it takes, so whoever sets up the server should be able
	// to change it.
	Limit int
}

// ServeStdio serves the client that started this program, until it closes
// standard input. Meanwhile os.Stdout is standard error, so that a stray
// print does not break the protocol.
func (server *Server) ServeStdio(ctx context.Context) error {
	output := os.Stdout
	os.Stdout = os.Stderr

	defer func() { os.Stdout = output }()

	return server.Serve(ctx, os.Stdin, output)
}

// Serve answers one client until the input ends or the context does.
func (server *Server) Serve(ctx context.Context, input io.Reader, output io.Writer) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	client := &connection{
		server: server, ctx: ctx, stop: stop, output: output,
		requests: map[string]*request{}, asked: map[string]chan bool{}, paused: map[string]*job{},
		saved: NewSavedResults(), places: make(chan struct{}, maxCallsAtOnce),
	}

	ended := make(chan error, 1)

	go func() { ended <- client.read(input) }()

	var err error

	select {
	case err = <-ended:
	case <-ctx.Done():
	}

	finished := make(chan struct{})

	go func() {
		// A message that is still being handled may start one more call.
		client.handling.Lock()
		defer client.handling.Unlock()

		client.calls.Wait()
		close(finished)
	}()

	time.AfterFunc(closingTime, stop)

	// A call that writes to a client that does not read never ends.
	select {
	case <-finished:
	case <-time.After(givingUpTime):
	}

	return cmp.Or(client.writeError(), err)
}

// connection is one client. A new one does not mean a new conversation.
type connection struct {
	server *Server
	ctx    context.Context
	stop   context.CancelFunc
	calls  sync.WaitGroup
	places chan struct{} // holds one for each call that runs

	handling sync.Mutex // held for each message, and by Serve once it ends

	writing     sync.Mutex
	output      io.Writer
	outputError error

	saved *Conversation // for clients without a handshake, whose calls may be of many conversations

	mutex        sync.Mutex
	isLegacy     bool // after a handshake
	asksUser     bool // as the handshake said
	conversation *Conversation
	requests     map[string]*request // running, by id
	asked        map[string]chan bool
	lastAsked    int
	paused       map[string]*job // waiting for the user, by the state the client sends back
}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type parameters struct {
	Meta map[string]json.RawMessage `json:"_meta"`

	// tools/call
	Name           string                     `json:"name"`
	Arguments      json.RawMessage            `json:"arguments"`
	InputResponses map[string]json.RawMessage `json:"inputResponses"`
	RequestState   string                     `json:"requestState"`

	// initialize
	ProtocolVersion string       `json:"protocolVersion"`
	Capabilities    capabilities `json:"capabilities"`

	// notifications/cancelled
	RequestID json.RawMessage `json:"requestId"`
}

type capabilities struct {
	Elicitation map[string]json.RawMessage `json:"elicitation"`
}

// canAsk reports whether the client shows a form to the user. One that names
// no kind of question means forms.
func (declared capabilities) canAsk() bool {
	_, hasForm := declared.Elicitation["form"]

	return declared.Elicitation != nil && (len(declared.Elicitation) == 0 || hasForm)
}

type object map[string]any

type failure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// ------------------------------------------------------ Reading and writing

func (client *connection) read(input io.Reader) error {
	reader := bufio.NewReader(input)

	for {
		line, isTooLong, err := readLine(reader)

		if isTooLong {
			client.fail(nil, parseError, fmt.Sprintf("the message is larger than %d MiB", maxMessageBytes>>20), nil)
		} else if line = bytes.TrimSpace(line); len(line) > 0 {
			client.handle(line)
		}

		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil || client.ctx.Err() != nil {
			return err
		}
	}
}

// readLine returns the next line. Of one that is too long it reads all and
// keeps nothing, so that the one after it can still be read.
func readLine(reader *bufio.Reader) (line []byte, isTooLong bool, err error) {
	for {
		part, err := reader.ReadSlice('\n')

		if isTooLong = isTooLong || len(line)+len(part) > maxMessageBytes; isTooLong {
			line = nil
		} else {
			line = append(line, part...)
		}

		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, isTooLong, err
		}
	}
}

func (client *connection) write(content object) {
	content["jsonrpc"] = "2.0"

	client.writing.Lock()
	defer client.writing.Unlock()

	if client.outputError != nil {
		return
	}

	encoder := json.NewEncoder(client.output)
	encoder.SetEscapeHTML(false)

	// Without its output the server is of no use to anybody.
	if client.outputError = encoder.Encode(content); client.outputError != nil {
		client.stop()
	}
}

func (client *connection) writeError() error {
	if !client.writing.TryLock() {
		return errors.New("the client does not read what it is sent")
	}

	defer client.writing.Unlock()

	return client.outputError
}

func (client *connection) fail(id json.RawMessage, code int, text string, data any) {
	client.write(object{"id": id, "error": failure{Code: code, Message: text, Data: data}})
}

// answer sends a result, as the client's version of the protocol has it.
func (client *connection) answer(id json.RawMessage, isModern bool, result object) {
	if isModern {
		result["resultType"] = cmp.Or[any](result["resultType"], "complete")
		meta, _ := result["_meta"].(object)

		if meta == nil {
			meta = object{}
		}

		meta[protocolPrefix+"serverInfo"] = client.serverInfo()
		result["_meta"] = meta
	}

	client.write(object{"id": id, "result": result})
}

func (client *connection) serverInfo() object {
	return object{"name": client.server.Name, "version": cmp.Or(client.server.Version, "0")}
}

// ----------------------------------------------------------------- Messages

func (client *connection) handle(line []byte) {
	client.handling.Lock()
	defer client.handling.Unlock()

	// Input cannot be stopped, so this may come after the server has ended.
	if client.ctx.Err() != nil {
		return
	}

	var received message

	if err := json.Unmarshal(line, &received); err != nil {
		if json.Valid(line) {
			client.fail(nil, invalidRequest, "a message must be one JSON object", nil)
		} else {
			client.fail(nil, parseError, "the message is not valid JSON: "+err.Error(), nil)
		}

		return
	}

	hasID := len(received.ID) > 0 && string(received.ID) != "null"

	if received.Method == "" {
		isResponse := received.Result != nil || received.Error != nil

		if hasID && !client.userAnswered(received) && !isResponse {
			client.fail(received.ID, invalidRequest, "there is no method", nil)
		}

		return
	}

	var given parameters

	if len(received.Params) > 0 {
		if err := json.Unmarshal(received.Params, &given); err != nil {
			if hasID {
				client.fail(received.ID, invalidParams, "the params are wrong: "+err.Error(), nil)
			}

			return
		}
	}

	if !hasID {
		if received.Method == "notifications/cancelled" {
			client.cancel(given.RequestID)
		}

		return
	}

	switch received.Method {
	case "initialize":
		client.initialize(received.ID, given)
		return
	case "ping":
		client.answer(received.ID, given.Meta[protocolPrefix+"protocolVersion"] != nil, object{})
		return
	}

	isModern, canAsk, isFine := client.versionOf(received.ID, given)

	if !isFine {
		return
	}

	switch received.Method {
	case "server/discover":
		client.answer(received.ID, isModern, client.introduction(object{
			"supportedVersions": []string{modernVersion}, "ttlMs": toolsMaxAge.Milliseconds(), "cacheScope": "private",
		}))

	case "tools/list":
		result := object{"tools": client.server.tools()}

		if isModern {
			result["ttlMs"], result["cacheScope"] = toolsMaxAge.Milliseconds(), "private"
		}

		client.answer(received.ID, isModern, result)

	case "tools/call":
		client.startCall(received.ID, given, isModern, canAsk)

	default:
		client.fail(received.ID, methodNotFound, "there is no method "+received.Method, nil)
	}
}

// introduction adds what a client learns of the server first.
func (client *connection) introduction(result object) object {
	result["capabilities"] = object{"tools": object{}}

	if client.server.Instructions != "" {
		result["instructions"] = client.server.Instructions
	}

	return result
}

func (client *connection) initialize(id json.RawMessage, given parameters) {
	version := legacyVersions[0]

	// Versions are dates, so the newest one that is not after the client's
	// is the one it most likely speaks too.
	for _, supported := range legacyVersions {
		if supported <= given.ProtocolVersion {
			version = supported
			break
		}
	}

	client.mutex.Lock()
	client.isLegacy = true
	client.asksUser = given.Capabilities.canAsk() && version != "2024-11-05"
	client.conversation = NewConversation(false)
	client.mutex.Unlock()

	client.answer(id, false, client.introduction(object{"protocolVersion": version, "serverInfo": client.serverInfo()}))
}

// versionOf tells which kind of protocol a request is of: each one says so,
// unless there was a handshake. It answers one that is neither.
func (client *connection) versionOf(id json.RawMessage, given parameters) (isModern, canAsk, isFine bool) {
	version, isStated := given.Meta[protocolPrefix+"protocolVersion"]

	client.mutex.Lock()
	isLegacy, asksUser := client.isLegacy, client.asksUser
	client.mutex.Unlock()

	if !isStated {
		if !isLegacy {
			client.fail(id, invalidParams, "_meta has no "+protocolPrefix+"protocolVersion, and there was no initialize", nil)
		}

		return false, asksUser, isLegacy
	}

	var requested string

	if json.Unmarshal(version, &requested) != nil || requested != modernVersion {
		client.fail(id, unsupportedVersion, "Unsupported protocol version", object{"supported": []string{modernVersion}, "requested": requested})
		return true, false, false
	}

	var declared *capabilities

	if json.Unmarshal(given.Meta[protocolPrefix+"clientCapabilities"], &declared) != nil || declared == nil {
		client.fail(id, invalidParams, "_meta has no "+protocolPrefix+"clientCapabilities", nil)
		return true, false, false
	}

	return true, declared.canAsk(), true
}

// -------------------------------------------------------------------- Tools

func (server *Server) tools() []object {
	tools := []object{}

	for _, offered := range server.Runner.Offered().All() {
		isReading := offered.Effect == Reads
		annotations := object{"readOnlyHint": isReading, "openWorldHint": !offered.Local}

		if !isReading {
			annotations["destructiveHint"] = offered.Effect == Destroys
		}

		tool := object{
			"name":        offered.Name,
			"description": offered.Description,
			"inputSchema": offered.Schema(),
			"annotations": annotations,
			"_meta":       object{MetaPrefix + "subjects": subjectsOf(offered)},
		}

		if offered.Title != "" {
			tool["title"] = offered.Title
			annotations["title"] = offered.Title // where versions before 2025-06-18 have it
		}

		tools = append(tools, tool)
	}

	return tools
}

// ToolSubjects tells a client which arguments a tool acts on, so that it can
// offer to always allow one path or address.
type ToolSubjects struct {
	Arguments []SubjectArgument `json:"arguments,omitempty"`

	// Unknown means that only the tool can tell, and it does not.
	Unknown bool `json:"unknown,omitempty"`
}

// SubjectArgument is an argument that names what a tool acts on.
type SubjectArgument struct {
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"` // such as path or url
}

func subjectsOf(offered Command) ToolSubjects {
	if offered.HasOwnSubjects {
		return ToolSubjects{Unknown: true}
	}

	var subjects ToolSubjects

	for _, parameter := range offered.Parameters {
		if parameter.Subject {
			subjects.Arguments = append(subjects.Arguments, SubjectArgument{Name: parameter.Name, Kind: parameter.Kind})
		}
	}

	return subjects
}

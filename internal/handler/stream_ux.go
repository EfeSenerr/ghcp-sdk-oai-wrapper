package handler

import (
	"fmt"
	"strings"
	"time"
)

// minSynthesisChars is the amount of main-agent text expected after sub-agent
// activity. Less than this means the main agent dispatched sub-agents and ended
// its turn without synthesizing their results, which triggers one auto-continue.
const minSynthesisChars = 300

// Timing of agentic streams (variables so tests can shorten them).
var (
	// streamHeartbeatInterval is the idle gap after which an SSE keepalive
	// comment is written.
	streamHeartbeatInterval = 10 * time.Second
	// streamIdleTimeout ends a stream after this long without any SDK event.
	streamIdleTimeout       = 10 * time.Minute
	streamIdleCheckInterval = 30 * time.Second
	// streamAbsoluteMax is the hard ceiling for one streamed completion.
	streamAbsoluteMax = 60 * time.Minute
)

// streamRenderer turns Copilot session events into the text stream shown by
// chat UIs such as Open WebUI (agentic sessions without caller tools):
//
//   - main-agent tokens stream live;
//   - each sub-agent's output is buffered per AgentID and emitted once, when
//     the sub-agent completes (or the turn ends), as a collapsible <details>
//     block so parallel sub-agents never interleave token-by-token;
//   - a main-agent final message emits only the part not already streamed as
//     deltas, so a post-tool answer that arrives without deltas is never
//     dropped and streamed text is never duplicated.
//
// It is not safe for concurrent use; the caller serializes access.
type streamRenderer struct {
	emit func(string)

	// mainStreamed counts the bytes of each main-agent message (by MessageID)
	// already emitted live via deltas.
	mainStreamed map[string]int
	// mainCharsSinceSub counts main-agent text emitted since the last
	// sub-agent activity (see needsContinue).
	mainCharsSinceSub int
	sawSubStarted     bool

	// subBuffers holds each sub-agent's committed transcript: its complete
	// final messages, in order. The SDK sends a final assistant.message with
	// the full content for every message, even when streaming and after tool
	// calls, so this captures intro and post-tool findings without duplicates.
	subBuffers map[string]*strings.Builder
	// subLive holds the in-flight deltas of a sub-agent's current message;
	// used only if its final message never arrives.
	subLive    map[string]*strings.Builder
	subOrder   []string // agent IDs in first-seen order
	subNames   map[string]string
	subFlushed map[string]bool
	// startedNames are display names from subagent.started events that carry
	// no agent ID; they are matched to agents by first-seen order.
	startedNames []string
}

func newStreamRenderer(emit func(string)) *streamRenderer {
	return &streamRenderer{
		emit:         emit,
		mainStreamed: map[string]int{},
		subBuffers:   map[string]*strings.Builder{},
		subLive:      map[string]*strings.Builder{},
		subNames:     map[string]string{},
		subFlushed:   map[string]bool{},
	}
}

func (r *streamRenderer) register(agentID string) *strings.Builder {
	b, ok := r.subBuffers[agentID]
	if !ok {
		b = &strings.Builder{}
		r.subBuffers[agentID] = b
		r.subOrder = append(r.subOrder, agentID)
	}
	return b
}

func (r *streamRenderer) live(agentID string) *strings.Builder {
	b, ok := r.subLive[agentID]
	if !ok {
		b = &strings.Builder{}
		r.subLive[agentID] = b
	}
	return b
}

// delta handles an assistant.message_delta event.
func (r *streamRenderer) delta(agentID, messageID, text string) {
	if agentID != "" {
		r.register(agentID)
		r.live(agentID).WriteString(text)
		r.mainCharsSinceSub = 0
		return
	}
	if text == "" {
		return
	}
	r.mainStreamed[messageID] += len(text)
	r.mainCharsSinceSub += len(text)
	r.emit(text)
}

// message handles a final assistant.message event.
func (r *streamRenderer) message(agentID, messageID, content string) {
	if agentID != "" {
		if content != "" {
			b := r.register(agentID)
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(content)
		}
		if lm := r.subLive[agentID]; lm != nil {
			lm.Reset()
		}
		r.mainCharsSinceSub = 0
		return
	}
	// Sub-agent dropdowns not shown yet precede the main agent's answer.
	r.flushAll()
	streamed := r.mainStreamed[messageID]
	delete(r.mainStreamed, messageID)
	if len(content) > streamed {
		tail := content[streamed:]
		r.mainCharsSinceSub += len(tail)
		r.emit(tail)
	}
}

// subStarted handles a subagent.started event.
func (r *streamRenderer) subStarted(agentID, name, description string) {
	r.sawSubStarted = true
	r.mainCharsSinceSub = 0
	if agentID != "" {
		r.register(agentID)
		r.subNames[agentID] = name
	} else {
		r.startedNames = append(r.startedNames, name)
	}
	desc := ""
	if description != "" {
		desc = " — " + description
	}
	n := len(r.startedNames) + len(r.subNames)
	r.emit(fmt.Sprintf("\n\n---\n**Sub-agent #%d started: %s**%s\n\n", n, name, desc))
}

// subCompleted handles a subagent.completed event: the agent's transcript is
// final, so its dropdown is emitted now.
func (r *streamRenderer) subCompleted(agentID string) {
	r.mainCharsSinceSub = 0
	for i, id := range r.subOrder {
		if id == agentID {
			r.emitDropdown(i, id)
			return
		}
	}
}

// subFailed handles a subagent.failed event.
func (r *streamRenderer) subFailed(name, errMsg string) {
	r.mainCharsSinceSub = 0
	r.emit(fmt.Sprintf("\n\n**Sub-agent failed: %s** — %s\n\n---\n\n", name, errMsg))
}

// flushAll emits a dropdown for every sub-agent not shown yet.
func (r *streamRenderer) flushAll() {
	for i, id := range r.subOrder {
		r.emitDropdown(i, id)
	}
}

// needsContinue reports whether sub-agents ran but the main agent wrote
// (almost) nothing afterwards, i.e. it ended its turn without a synthesis.
func (r *streamRenderer) needsContinue() bool {
	return r.sawSubStarted && r.mainCharsSinceSub < minSynthesisChars
}

// emitDropdown emits one sub-agent's transcript as a collapsed <details> block
// exactly once. Open WebUI requires the newline after <details> and the
// <summary> line, and renders the block only once </details> arrives, so it
// is never emitted partially.
func (r *streamRenderer) emitDropdown(i int, id string) {
	if r.subFlushed[id] {
		return
	}
	content := ""
	if b := r.subBuffers[id]; b != nil {
		content = strings.TrimSpace(b.String())
	}
	if content == "" {
		if lm := r.subLive[id]; lm != nil {
			content = strings.TrimSpace(lm.String())
		}
	}
	if content == "" {
		return
	}
	r.emit(fmt.Sprintf("\n\n<details>\n<summary>%s — findings (click to expand)</summary>\n\n%s\n\n</details>\n\n", r.label(i, id), content))
	r.subFlushed[id] = true
}

func (r *streamRenderer) label(i int, id string) string {
	name := r.subNames[id]
	if name == "" {
		// Agents named via ID-less started events, in first-seen order.
		unnamed := 0
		for _, oid := range r.subOrder[:i] {
			if r.subNames[oid] == "" {
				unnamed++
			}
		}
		if unnamed < len(r.startedNames) {
			name = r.startedNames[unnamed]
		}
	}
	if name == "" {
		return fmt.Sprintf("Sub-agent #%d", i+1)
	}
	return fmt.Sprintf("%s #%d", name, i+1)
}

// humanDuration renders whole minutes as "N minutes" for user-facing notes.
func humanDuration(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	return d.String()
}

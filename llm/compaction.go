package llm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/imgproj"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// Compaction keeps a conversation within its context budget. Requests carry
// the history as contextView shows it, a pure function of the durable history
// and the compaction markers in it (messages.Compaction), so a conversation's
// requests keep a stable prefix between compactions, and every run of it, in
// any agent, sends the same thing. When a request outgrows compactAt of its
// budget, the agent compacts before sending it, in one of two tiers:
//
//   - Clearing: tool results older than the newest protectedResults of the
//     budget, which the model has already read, become short notes (a receipt
//     for stored output, a recall tool's stub, or a note of what was cleared).
//     This needs no model call, and stands when it brings the request under
//     clearTarget of the budget, or under compactAt when the request does
//     not fit or a provider rejected it.
//   - Summarizing: the compaction model (AgentConfig.CompactionModel, or the
//     request's own model) summarizes the conversation, which requests then
//     carry in place of everything before the marker. A turn in progress that
//     is no more than keptTurn of the budget stays verbatim after the summary.
//
// A provider's rejection of a request as too long for its context window
// compacts at once, or, when the output reserve is what did not fit, cuts
// it, and sends the request again (see learnOverflow). The markers leave the
// history whole: read_transcript still pages and searches everything they
// left out of requests.
const (
	compactAt        = 0.9
	clearTarget      = 0.6
	protectedResults = 0.2
	keptTurn         = 0.25
)

// contextView is history as requests carry it: without internal messages,
// with the last summary in place of the conversation it covers, and with the
// tool results the clear markers cover cleared. The result is a fresh slice;
// messages share their content with history.
func contextView(history []messages.ChatMessage, p projectionTools) []messages.ChatMessage {
	return contextViewWithExtra(history, p, 1)
}

// summaryPrefixCache memoizes the scanned system messages and covered image
// parts before a compaction summary within one agentRun so repeated iterations
// avoid re-scanning immutable pre-compaction history.
type summaryPrefixCache struct {
	valid            bool
	summary          int
	start            int
	systems          []messages.ChatMessage
	images           []messages.ContentPart
	hasVisibleImages bool
}

func contextViewWithExtra(history []messages.ChatMessage, p projectionTools, extra int) []messages.ChatMessage {
	return contextViewWithCache(history, p, extra, nil)
}

func contextViewWithCache(history []messages.ChatMessage, p projectionTools, extra int, cache *summaryPrefixCache) []messages.ChatMessage {
	summary := lastSummary(history, len(history))
	start := 0
	if summary >= 0 {
		start = summaryStart(history, summary)
	}
	cleared := clearedThroughFrom(history, start)
	outCap := max(len(history)-start, 0) + max(extra, 0) + 4
	out := make([]messages.ChatMessage, 0, outCap)
	if summary >= 0 {
		c, _ := history[summary].Compaction()
		// While the summary covers the request in progress (no real user
		// message follows it), keep its selected images, including historical
		// attachments named by the latest user, not just direct attachments.
		needWorking := start == summary+1 && lastIndex(history[summary+1:], isRealUser) < 0
		var images, working []messages.ContentPart
		hasVisibleImages := false
		if cache != nil && cache.valid && cache.summary == summary && cache.start == start {
			out = append(out, cache.systems...)
			hasVisibleImages = cache.hasVisibleImages
			if !needWorking {
				images = cache.images
			}
		} else {
			var systems []messages.ChatMessage
			var coveredImages []messages.ContentPart
			for i := 0; i < start; i++ {
				msg := history[i]
				if msg.Role == messages.MessageRoleInternal {
					continue
				}
				if msg.Role == messages.MessageRoleSystem {
					out = append(out, msg)
					if cache != nil {
						systems = append(systems, msg)
					}
				}
				for _, part := range msg.Parts {
					if imgproj.IsImagePart(part) {
						hasVisibleImages = true
						if !needWorking || cache != nil {
							coveredImages = append(coveredImages, part)
						}
					}
				}
			}
			if !needWorking {
				images = coveredImages
			}
			if cache != nil {
				*cache = summaryPrefixCache{
					valid:            true,
					summary:          summary,
					start:            start,
					systems:          systems,
					images:           coveredImages,
					hasVisibleImages: hasVisibleImages,
				}
			}
		}
		if needWorking && hasVisibleImages {
			// Only model-visible images may become part of the summary.
			// Internal messages can hold private media that must never become
			// referable.
			covered := messages.ModelVisible(history[:start])
			current, reply := -1, len(covered)
			selection, err := imgproj.Select(covered)
			if err != nil {
				// Invalid references cannot select historical images; direct
				// attachments remain available as they were before compaction.
				current, reply = lastIndex(covered, isRealUser), lastIndex(covered, isAssistant)
			}
			for i, msg := range covered {
				for j, part := range msg.Parts {
					switch {
					case !imgproj.IsImagePart(part):
					case selection.Selected[[2]int{i, j}] || current >= 0 && (i == current || msg.Role == messages.MessageRoleTool && i > reply):
						working = append(working, part)
					default:
						images = append(images, part)
					}
				}
			}
		}
		// The summarized messages' other images stay referable: the
		// projection sends one only when the latest request names it.
		out = append(out, summaryMessage(c.Summary, images, p))
		if len(working) > 0 {
			out = append(out, messages.ChatMessage{
				Role:  messages.MessageRoleUser,
				Parts: append([]messages.ContentPart{{Type: "text", Text: "Images of the request in progress, which the summary above covers:"}}, working...),
			})
		}
	}
	for i := start; i < len(history); i++ {
		msg := history[i]
		if msg.Role == messages.MessageRoleInternal {
			continue
		}
		if i <= cleared {
			msg = clearedMessage(msg, p)
		}
		out = append(out, msg)
	}
	return out
}

// RequestView is history as an agent with tools sends it: compaction
// markers applied, summaries in place of what they cover and cleared tool
// results as their notes, without internal messages. history is only read.
func RequestView(history []messages.ChatMessage, tools []tools.Tool) []messages.ChatMessage {
	return contextView(history, projectionToolsFor(tools))
}

// CompactionPoint is the size over which a request budgeted at budget tokens
// is compacted before it is sent, 0 for an unlimited budget.
func CompactionPoint(budget int) int {
	if budget <= 0 {
		return 0
	}
	return int(compactAt * float64(budget))
}

// lastSummary is the index of the last summary marker before end, or -1.
func lastSummary(history []messages.ChatMessage, end int) int {
	for i := end - 1; i >= 0; i-- {
		if history[i].Role != messages.MessageRoleInternal {
			continue
		}
		if c, ok := history[i].Compaction(); ok && c.Summary != "" {
			return i
		}
	}
	return -1
}

// keptTurnStart is where the turn in progress before end begins: the last
// real user message after the last summary before end, or -1. A summary
// marker at end that keeps its turn keeps the messages from there.
func keptTurnStart(history []messages.ChatMessage, end int) int {
	if u := lastIndex(history[:end], isRealUser); u > lastSummary(history, end) {
		return u
	}
	return -1
}

// summaryStart is the start of the verbatim history following a summary.
func summaryStart(history []messages.ChatMessage, summary int) int {
	c, _ := history[summary].Compaction()
	if turn := keptTurnStart(history, summary); c.KeepsTurn && turn >= 0 {
		return turn
	}
	return summary + 1
}

// clearedThrough is the index of the newest tool result a clear marker
// covers, or -1. A marker names the last result with its tool call id
// before it.
func clearedThrough(history []messages.ChatMessage) int {
	return clearedThroughFrom(history, 0)
}

// clearedThroughFrom computes the newest tool result at or after start covered
// by a clear marker at or after start (or start-1 when none applies).
func clearedThroughFrom(history []messages.ChatMessage, start int) int {
	through := start - 1
	for m := start; m < len(history); m++ {
		if history[m].Role != messages.MessageRoleInternal {
			continue
		}
		c, ok := history[m].Compaction()
		if !ok || c.ClearThrough == "" {
			continue
		}
		for i := m - 1; i > through; i-- {
			if history[i].Role == messages.MessageRoleTool && history[i].ToolCallID == c.ClearThrough {
				through = i
				break
			}
		}
	}
	return through
}

// summaryMessage is how requests carry a summary: a synthetic user message,
// with the images of the messages it covers.
func summaryMessage(summary string, images []messages.ContentPart, p projectionTools) messages.ChatMessage {
	note := "[The conversation before this point was compacted into the summary below."
	if p.transcriptReadable {
		note += " Its full text remains readable: call read_transcript to page or search it."
	}
	msg := syntheticUserMessage(note + "]\n\n" + summary)
	if len(images) > 0 {
		// Providers send a message's parts in place of its content once it
		// has any, and preparation for a model that cannot view images turns
		// the images into text parts: the summary leads the parts.
		promoteMessageContentToTextPart(&msg)
		msg.Parts = append(msg.Parts, images...)
	}
	return msg
}

// clearedMessage is msg as a clear marker leaves it: a tool result as its
// note, when that is smaller; anything else as it is.
func clearedMessage(msg messages.ChatMessage, p projectionTools) messages.ChatMessage {
	if msg.Role == messages.MessageRoleTool {
		if content, ok := clearedForm(msg, p); ok {
			msg.Content = content
		}
	}
	return msg
}

// clearedForm is the note a cleared tool result stands as, and whether it
// is smaller than the result. Denials and interruptions stay as they are.
func clearedForm(msg messages.ChatMessage, p projectionTools) (string, bool) {
	if msg.Content == ToolDeniedContent || msg.Content == ToolInterruptedContent {
		return "", false
	}
	var content string
	if stub, ok := p.recall.stub(msg.ToolName); ok {
		content = appendArtifactDescriptors(stub, msg, "")
	} else if ref := textArtifactRef(msg); ref != nil {
		content = appendArtifactDescriptors(artifactReceipt(*ref), msg, ref.ID)
	} else {
		content = clearedNote(msg, p)
	}
	if estimatedStringTokens(content) >= estimatedStringTokens(msg.Content) {
		return "", false
	}
	return content, true
}

// clearedNote is the note a cleared inline result stands as. Counting its
// lines reads the whole result, so a run keeps the notes it makes.
func clearedNote(msg messages.ChatMessage, p projectionTools) string {
	key := clearedKey{content: msg.Content, readable: p.transcriptReadable}
	note, ok := p.notes[key]
	if !ok {
		hint := "Call the tool again if you need it."
		if p.transcriptReadable {
			hint = "read_transcript can page or search it."
		}
		// Lines are counted as an artifact's are, so a note and a receipt
		// of the same output agree: a trailing newline ends a line, not
		// starts one.
		lines := strings.Count(msg.Content, "\n")
		if !strings.HasSuffix(msg.Content, "\n") {
			lines++
		}
		note = fmt.Sprintf("[Earlier tool output cleared from context: %d bytes, %d lines. %s]", len(msg.Content), lines, hint)
		if p.notes != nil {
			p.notes[key] = note
		}
	}
	return appendArtifactDescriptors(note, msg, "")
}

// The features OnAdaptation reports compactions under: one that happened or
// is under way, and one that failed or was withdrawn.
const (
	FeatureCompaction        = "compaction"
	FeatureCompactionFailure = "compaction-failure"
)

// CompactionNote says what compaction c did, as transcripts show it: its
// tool results cleared, or a summary made, on model when that is not the
// conversation's own ("").
func CompactionNote(c messages.Compaction, model string) string {
	switch {
	case c.Summary == "":
		return "Context compacted · tool results cleared"
	case model != "":
		return "Context compacted · summarized with " + ModelName(model)
	}
	return "Context compacted · summarized"
}

// groupDigits renders n with its thousands separated by commas.
func groupDigits(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// adapt reports a note to the caller.
func (r *agentRun) adapt(note RequestAdaptation) {
	if r.cb != nil && r.cb.OnAdaptation != nil {
		r.cb.OnAdaptation(note)
	}
}

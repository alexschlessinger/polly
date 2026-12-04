package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
)

func tabViewTarget(tab *replTab) viewTarget {
	return viewTarget{session: sessions.ViewTarget{ID: tab.viewID(), Name: tab.name}}
}

// These navigation functions are loop-owned and safe while the main model is
// locked. Storage and other models are inspected later, outside that lock.
func (r *managedREPL) inspect(target viewTarget) {
	w := r.workspace()
	i := &w.inspector
	if target.session.ID == "" {
		if resolved, ok := w.resolved[viewTarget{session: target.session}.key()]; ok {
			target.session = resolved
		}
	}
	// A store-resolved target aliases its name-keyed state under the ID key,
	// so a second click through the original link is the same selection.
	same := i.target.key() == target.key() || w.states[target.key()] != nil && w.states[target.key()] == w.states[i.target.key()]
	if i.open && same {
		return
	}
	r.retireInspector(w)
	// Every switch into a view starts at its bottom, following new output.
	w.viewState(target).resetScroll()
	if len(i.history) > 0 {
		i.history = i.history[:i.position+1]
	}
	i.history = append(i.history, target)
	i.position = len(i.history) - 1
	i.target, i.open = target, true
	i.generation++
}

func (r *managedREPL) retireInspector(w *sessionWorkspace) {
	i := &w.inspector
	v := i.current
	if v != nil && v.model != nil {
		rememberViewPosition(v.model, w.viewState(i.target))
	}
	if v != nil && v.model != nil && v.info != nil && !v.loading && v.revision != "" {
		r.childViews.put(&cachedChildView{key: "inspector:" + v.target.key(), info: v.info, model: v.model, view: v, bytes: v.bytes, used: r.childViews.visit()})
	}
	i.current = nil
}

func (r *managedREPL) closeInspector() {
	w := r.workspace()
	r.retireInspector(w)
	w.inspector.open, w.inspector.searching, w.inspector.focused = false, false, false
	w.inspector.keyboardAction = ""
	w.inspector.generation++
}

func (r *managedREPL) inspectorHistory(delta int) {
	w := r.workspace()
	i := &w.inspector
	next := i.position + delta
	if next < 0 || next >= len(i.history) {
		return
	}
	r.retireInspector(w)
	if i.history[next].kind != agentsViewKind {
		w.viewState(i.history[next]).resetScroll()
	}
	i.position, i.target, i.open = next, i.history[next], true
	i.generation++
}

// targetsVisibleTab reports whether target names the workspace's main
// session, by identity when the target carries one and by name otherwise.
func (r *managedREPL) targetsVisibleTab(target viewTarget) bool {
	root := r.visibleTab()
	if target.session.ID != "" {
		return target.session.ID == root.viewID()
	}
	return target.session.Name != "" && target.session.Name == root.name
}

func (r *managedREPL) inspectionTab(target viewTarget) *replTab {
	for _, tab := range r.tabs {
		if target.session.ID != "" {
			if tab.viewID() == target.session.ID {
				return tab
			}
		} else if target.session.Name != "" && tab.name == target.session.Name {
			return tab
		}
	}
	return nil
}

// refreshInspector runs before paint with no model locks held. Live source
// snapshots are copied under one lock; layout and I/O happen on a worker.
func (r *managedREPL) refreshInspector(width int) {
	w := r.workspace()
	i := &w.inspector
	// A detached view has nothing to wrap for until its screen arrives.
	if !i.open || r.viewDetached && r.surface.inner.Empty() {
		return
	}
	if i.target.kind == agentsViewKind {
		r.refreshAgentsInspector(r.projectionGeometry(width))
		return
	}
	geometry := r.projectionGeometry(width)
	state := *w.viewState(i.target)
	state.sections = maps.Clone(state.sections)
	if i.current == nil {
		if cached := r.childViews.take("inspector:" + i.target.key()); cached != nil && cached.view != nil {
			i.current = cached.view
			// Cached provisional output is not proof that its invocation still
			// exists. Reopening always samples live then validates saved state.
			i.refreshAt = time.Time{}
		}
		if i.current == nil && i.target.kind == conversationViewKind && i.target.session.ID != "" {
			if cached := r.childViews.take(i.target.session.ID); cached != nil {
				m := cached.model
				i.current = &viewInstance{target: i.target, view: conversationView{}, model: m, info: cached.info, revision: cached.info.Revision, bytes: cached.bytes, geometry: viewGeometry{width: m.visual.width, nativeImages: m.nativeImages, cellWidth: m.imageCellWidth, cellHeight: m.imageCellHeight}}
			}
		}
		if i.current == nil {
			i.current = &viewInstance{target: i.target, view: viewFor(i.target.kind)}
		}
	}
	v := i.current
	if v.loading {
		return
	}
	live := r.inspectionTab(i.target)
	liveReader, liveIdentity := r.inspectorLiveSource(i.target)
	if i.target.kind == swarmViewKind || live != nil && live.childView != nil {
		live = nil
	}
	// Calls the owning runtime reports as running join the projection; the
	// transcript records them only once they settle or checkpoint.
	var liveTools []swarm.LiveToolActivity
	if live == nil && i.target.kind == conversationViewKind && !r.targetsVisibleTab(i.target) {
		liveTools = r.inspectedLiveTools()
	}
	liveKey := liveToolsKey(liveTools)
	noticeText, noticeErr := r.inspectedExecutionNotice(i.target)
	if i.target.kind == conversationViewKind {
		v.view = conversationView{}
	}
	if v.unavailable || v.failures > 0 && time.Now().Before(v.retryAt) {
		if v.model != nil && v.geometry != geometry {
			v.view.Rows(v.model, geometry.width)
			v.geometry = geometry
		}
		return
	}
	var source viewSource
	saved, savedRevision, savedBytes := v.saved, v.savedRevision, v.savedBytes
	savedIdentity := v.live.identity
	var liveStatus inspectorLiveStatus
	if live != nil {
		liveStatus.active = true
		m := live.model
		m.mu.Lock()
		if i.target.kind == conversationViewKind {
			// A hidden tab's running tool rows tick only when something
			// paints them; the inspector is that something.
			m.refreshActiveTools()
		}
		revision := fmt.Sprintf("live:%p:%s:%q:%d:%d:%d:%d:%d", m, live.name, m.status.description, m.visual.revision, m.streamRaw.Len(), m.displayCatalog.version, m.turnReasoningID, m.thinkingSegmentStart.UnixNano())
		source.info = &sessions.SessionView{ID: live.viewID(), Metadata: &sessions.Metadata{Name: live.name, Title: m.status.title, TitleSource: m.status.titleSource, Parent: live.parentName, Description: m.status.description}, Artifacts: m.artifactStore}
		// The saved view's ParentID is the stable ancestry; a runtime parent
		// tab only stands in when the tab was never read from the store.
		if live.childView != nil && live.childView.ParentID != "" {
			source.info.ParentID = live.childView.ParentID
		} else if live.parent != nil {
			source.info.ParentID = live.parent.viewID()
		}
		// Titles and sequence status can change without changing the displayed
		// result. Updating them must not cause artifact reads or formatting.
		v.info = source.info
		if v.revision == revision && v.geometry == geometry && v.stateRevision == state.revision {
			m.mu.Unlock()
			return
		}
		if i.target.kind == conversationViewKind {
			source.model = childDisplayCopy(m)
			// A live view needs the display clock, without inheriting execution
			// state. Saved and retired display snapshots keep their banked time.
			source.model.turnReasoningID = m.turnReasoningID
			source.model.thinkingSegmentStart = m.thinkingSegmentStart
			// A hidden live stream has not materialized Markdown into its entry.
			if m.currentAssistant >= 0 && m.currentAssistant < len(source.model.transcript) {
				source.model.transcript[m.currentAssistant].markdown = m.streamRaw.String()
				source.model.markdownPending = true
			}
			source.model.workspaceChanges = m.workspaceChanges
			source.model.toolBaseDir = m.toolBaseDir
			source.model.artifactStore = m.artifactStore
		}
		m.mu.Unlock()
		source.revision = revision
	} else if v.revision != "" && v.geometry == geometry && v.stateRevision == state.revision && time.Since(i.refreshAt) < r.inspectorRefreshInterval(i.target) {
		return
	}
	i.refreshAt = time.Now()
	var reader sessions.ViewStore
	if r.state != nil {
		reader, _ = r.state.sessionStore.(sessions.ViewStore)
	}
	target, generation := i.target, i.generation
	knownRevision := ""
	if live == nil && saved != nil {
		knownRevision = savedRevision
	}
	previousRevision := v.revision
	previousOutputs := inlineToolOutputSnapshots(v.model)
	sameLayout := v.model != nil && v.geometry == geometry && v.stateRevision == state.revision
	v.loading = true
	swarmState := r.state
	cfg := r.config.backgroundSnapshot()
	if !r.background(func() {
		var err error
		if target.kind == swarmViewKind {
			if swarmState == nil || swarmState.swarm == nil {
				err = fmt.Errorf("swarm runtime unavailable")
			} else {
				state, e := swarmState.swarm.State(r.work.ctx)
				err = e
				if err == nil {
					parent := swarmState.swarm.ParentState(state)
					body := swarmInspectorTextFor(state, &parent, target.item, swarmState.swarm.ID)
					source.model = newReplModel()
					source.model.appendLine(style.Escape(body))
					data, _ := json.Marshal(state)
					source.revision = fmt.Sprintf("swarm:%x", sha256.Sum256(data))
					source.info = &sessions.SessionView{ID: target.session.ID, Metadata: &sessions.Metadata{Name: target.session.Name}, Revision: source.revision}
				}
			}
		}
		if source.model == nil && err == nil {
			if reader == nil {
				err = fmt.Errorf("saved views unavailable")
			} else {
				var transcript swarm.LiveTranscript
				source.info, transcript, liveStatus, err = readInspectorConversation(r.work.ctx, reader, target.session, knownRevision, liveReader, liveIdentity)
				if err == nil && target.kind == conversationViewKind {
					if liveStatus.identity.execution == "" && source.info.Revision == savedRevision {
						// Eviction of terminal runtime metadata does not change a
						// checkpoint whose execution identity was already verified.
						liveStatus.identity = savedIdentity
					}
					if !source.info.Unchanged {
						saved = prepareChildDisplay(source.info, cfg, geometry.width)
						savedRevision = source.info.Revision
						resolveToolBaseDir(r.work.ctx, reader, source.info, saved)
						if saved.hasAgentRows() {
							// Saved spawn rows link to their sessions the way a
							// live tab's do; otherwise nested agents are reachable
							// only through the Agents picker.
							if summaries, e := reader.(sessions.SessionStore).ListSummaries(r.work.ctx); e == nil {
								saved.hydrateAgentSessions(source.info.Metadata.Name, summaries)
							}
						}
						if swarmState != nil && swarmState.swarm != nil && swarmState.swarm.ID == source.info.ID {
							if snapshot, e := swarmState.swarm.State(r.work.ctx); e == nil {
								saved.hydrateSwarmAgents(snapshot)
							}
						}
						saved.artifactStore = nil
						savedBytes = childViewSize(saved)
						saved.artifactStore = source.info.Artifacts
					}
					source.revision = inspectorConversationRevision(source.info, transcript, liveStatus)
					if liveKey != "" {
						source.revision += "|live:" + liveKey
					}
					if noticeText != "" {
						source.revision += fmt.Sprintf("|notice:%v:%s", noticeErr, noticeText)
					}
					if !sameLayout || source.revision != previousRevision {
						if liveStatus.active {
							source.model = prepareLiveDisplay(saved, transcript.Messages)
						} else {
							source.model = childDisplayCopy(saved)
						}
						source.model.artifactStore = source.info.Artifacts
						if noticeText != "" {
							if noticeErr {
								source.model.appendErrorLine(noticeText)
							} else {
								source.model.appendNoticeLine("Paused: " + noticeText)
							}
						}
					}
				}
			}
		}
		var model *replModel
		var size int64
		reused := err == nil && source.revision != "" && sameLayout && source.revision == previousRevision
		if err == nil && !reused {
			// Runtime-only rows must exist before both output handoff and the
			// view's sticky disclosure choices are applied.
			if source.model != nil {
				source.model.adoptLiveTools(liveTools)
			}
			carryInlineToolOutputs(source.model, previousOutputs)
			model, err = v.view.Project(r.work.ctx, source, state)
			if err == nil {
				model.nativeImages, model.imageCellWidth, model.imageCellHeight = geometry.nativeImages, geometry.cellWidth, geometry.cellHeight
				model.transcriptRows(geometry.width)
				store := model.artifactStore
				model.artifactStore = nil
				size = childViewSize(model) + savedBytes
				model.artifactStore = store
			}
		}
		if source.info != nil {
			source.info.History = nil
		}
		if err != nil {
			model = newReplModel()
			model.appendErrorLine(err.Error())
			model.transcriptRows(geometry.width)
		}
		r.postUI(r.work.ctx, func() {
			if !i.open || i.generation != generation || i.current != v {
				return
			}
			v.loading = false
			if liveReader != nil {
				_, currentIdentity := r.inspectorLiveSource(i.target)
				if currentIdentity != liveIdentity {
					// A follow-up/rebind superseded the sampled execution while
					// storage or projection was in flight. Retry, never land it.
					i.refreshAt = time.Time{}
					return
				}
			}
			// A disclosure toggled while this projection was in flight applied
			// to the current model; landing the older snapshot would undo it.
			// The next paint reprojects at the newer state.
			if w.viewState(i.target).revision != state.revision {
				return
			}
			if err == nil {
				v.failures, v.unavailable = 0, false
			}
			v.live = liveStatus
			if err == nil {
				v.saved, v.savedRevision, v.savedBytes = saved, savedRevision, savedBytes
			}
			if reused {
				v.info = source.info
				return
			}
			if err != nil {
				v.revision = ""
				v.failures = min(v.failures+1, 6)
				v.unavailable = errors.Is(err, sessions.ErrSessionNotFound) || reader == nil && live == nil
				v.retryAt = time.Now().Add(min(30*time.Second, time.Second<<uint(v.failures-1)))
			} else {
				v.revision, v.info = source.revision, source.info
				if source.info.ID != "" {
					// Keep the original key for UI state while replacing all future
					// store lookups with the resolved immutable identity.
					i.target.session.ID = source.info.ID
					i.target.session.Name = source.info.Metadata.Name
					v.target.session.ID = source.info.ID
					v.target.session.Name = source.info.Metadata.Name
					w.states[i.target.key()] = w.viewState(target)
					i.history[i.position] = i.target
					if target.session.ID == "" {
						if w.resolved == nil {
							w.resolved = make(map[string]sessions.ViewTarget)
						}
						w.resolved[viewTarget{session: target.session}.key()] = i.target.session
					}
				}
			}
			latest := w.viewState(i.target)
			if v.model != nil {
				rememberViewPosition(v.model, latest)
			}
			restoreViewPosition(model, latest)
			v.model, v.geometry = model, geometry
			v.stateRevision = state.revision
			v.bytes = size
		})
	}) {
		v.loading = false
	}
}

// inspectedExecutionNotice returns the swarm execution's recorded failure or
// pause reason for a stopped/failed member so it can appear at the bottom of
// the projected transcript while keeping the header strictly one line.
func (r *managedREPL) inspectedExecutionNotice(target viewTarget) (text string, isError bool) {
	if target.kind != conversationViewKind || r.targetsVisibleTab(target) {
		return "", false
	}
	owner := r.rootTab(r.visibleTab())
	if owner == nil || owner.swarmSnapshot == nil {
		return "", false
	}
	member := owner.swarmSnapshot.Members[target.session.ID]
	if member == nil || member.Control == swarm.MemberControlStopped {
		return "", false
	}
	e := owner.swarmSnapshot.Executions[member.Execution]
	if e == nil || (e.Status != "paused" && e.Status != "failed") || e.Error == "" {
		return "", false
	}
	return style.SanitizeImageText(e.Error), e.Status == "failed"
}

const inspectorLiveRefreshInterval = 100 * time.Millisecond

// Only the selected member's bounded transcript is copied. Agent list/status
// paints continue to use the metadata-only LiveActivities snapshot.
type inspectorLiveReader interface {
	LiveTranscript(string) (swarm.LiveTranscript, bool)
}

type inspectorLiveIdentity struct {
	execution  string
	generation int
}

type inspectorLiveStatus struct {
	active, truncated, incomplete bool
	// identified also records an invalidated durable binding. Such a view
	// must not fall back to assignment-text matching as legacy history does.
	identified bool
	// identity records a verified saved/live pairing, even after settlement.
	// It is not inferred from the user-facing assignment text.
	identity inspectorLiveIdentity
}

// inspectorLiveSource uses the workspace owner's runtime, including while the
// visible tab is a saved child. Merely opening an inspector never acquires a
// session lease or starts an agent.
func (r *managedREPL) inspectorLiveSource(target viewTarget) (inspectorLiveReader, inspectorLiveIdentity) {
	if target.kind != conversationViewKind || target.session.ID == "" {
		return nil, inspectorLiveIdentity{}
	}
	owner := r.rootTab(r.visibleTab())
	if owner.state == nil || owner.state.swarm == nil || owner.swarmSnapshot == nil {
		return nil, inspectorLiveIdentity{}
	}
	member := owner.swarmSnapshot.Members[target.session.ID]
	if member == nil {
		return nil, inspectorLiveIdentity{}
	}
	execution := owner.swarmSnapshot.Executions[member.Execution]
	if execution == nil {
		return nil, inspectorLiveIdentity{}
	}
	return owner.state.swarm, inspectorLiveIdentity{execution.ID, execution.Generation}
}

func (r *managedREPL) inspectorRefreshInterval(target viewTarget) time.Duration {
	if reader, _ := r.inspectorLiveSource(target); reader != nil {
		owner := r.rootTab(r.visibleTab())
		member := owner.swarmSnapshot.Members[target.session.ID]
		if agentExecutionBusy(owner.swarmSnapshot, member) {
			return inspectorLiveRefreshInterval
		}
		// A terminal/absent snapshot must replace the last provisional render
		// promptly even if the execution status has already become idle.
		if v := r.workspace().inspector.current; v != nil && v.live.active {
			return inspectorLiveRefreshInterval
		}
	}
	return time.Second
}

// readInspectorConversation deliberately samples live BEFORE the saved view.
// A checkpoint racing these reads either leaves a matching prefix or makes the
// pair unusable. Never append by content/role similarity, and never read Intent.
// Even an absent/settled live snapshot must read storage: it can acknowledge the
// final checkpoint and invalidate a previously painted provisional response.
func readInspectorConversation(ctx context.Context, reader sessions.ViewStore, target sessions.ViewTarget, knownRevision string, liveReader inspectorLiveReader, identity inspectorLiveIdentity) (*sessions.SessionView, swarm.LiveTranscript, inspectorLiveStatus, error) {
	var live swarm.LiveTranscript
	var available bool
	if liveReader != nil {
		live, available = liveReader.LiveTranscript(target.ID)
	}
	info, err := reader.ReadView(ctx, target, knownRevision)
	if err != nil {
		return nil, swarm.LiveTranscript{}, inspectorLiveStatus{}, err
	}
	var status inspectorLiveStatus
	if info.Metadata != nil {
		status.identified = info.Metadata.Transcript != nil
		if saved := info.Metadata.Transcript; saved != nil && saved.Execution != "" && saved.Generation > 0 && saved.Sequence == info.Sequence {
			status.identity = inspectorLiveIdentity{saved.Execution, saved.Generation}
		}
	}
	matches := available && live.Ready && identity.execution != "" &&
		live.Execution == identity.execution && live.Generation == identity.generation &&
		(live.SessionID == "" || live.SessionID == info.ID) && info.Sequence == live.BaseSequence &&
		(!status.identified || status.identity == identity)
	if !matches {
		return info, swarm.LiveTranscript{}, status, nil
	}
	if live.Settled {
		// Failed/canceled partials are not committed assistant content. Retain
		// only an honest notice; the saved checkpoint is the source of truth.
		return info, swarm.LiveTranscript{}, inspectorLiveStatus{incomplete: live.Incomplete, identified: true, identity: identity}, nil
	}
	return info, live, inspectorLiveStatus{active: true, truncated: live.Truncated, identified: true, identity: identity}, nil
}

func inspectorConversationRevision(info *sessions.SessionView, live swarm.LiveTranscript, status inspectorLiveStatus) string {
	if status.active {
		return fmt.Sprintf("%s/live:%s:%d:%d:%d", info.Revision, live.Execution, live.Generation, live.Epoch, live.Revision)
	}
	if status.incomplete {
		return info.Revision + "/incomplete"
	}
	return info.Revision
}

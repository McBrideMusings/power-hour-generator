package dashboard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"powerhour/internal/cache"
	"powerhour/internal/cachedoctor"
	"powerhour/internal/config"
	"powerhour/internal/library"
	"powerhour/internal/paths"
	"powerhour/internal/playback"
	"powerhour/internal/project"
	"powerhour/internal/render"
	"powerhour/internal/render/job"
	"powerhour/internal/render/state"
	"powerhour/pkg/csvplan"
)

type tickMsg time.Time

// errorNoteTicks controls how long a per-row error note (e.g. a failed
// fetch) stays visible before expiring, at 150ms per tick (~15s).
const errorNoteTicks = 100

// dashboardChromeLines is the fixed outer chrome every dashboard view's
// content area must fit within: header(1) + blank(1) + blank(1) + status(1)
// + footer(1) = 5 lines. Model.View() pads content to this budget so the
// status/footer stay fixed at the bottom regardless of which view is
// active; every view that computes its own visible-row or content-height
// budget must derive it from this constant (plus that view's own extra
// header/section-label lines) so the numbers can't drift independently
// when the outer chrome layout changes.
const dashboardChromeLines = 5

// interactionMode tracks what the user is doing.
type interactionMode int

const (
	modeNormal          interactionMode = iota
	modeInput                           // text input active
	modeConfirmDelete                   // waiting for y/n
	modeInlineEdit                      // editing a row's fields inline
	modeCacheInlineEdit                 // editing a cache entry's fields inline
	modeAddClip                         // add-clip slot focused (paste link/path/CSV)
	modeAddCache                        // cache add-slot focused (paste URL, YouTube ID, or local path)
)

// Model is the top-level bubbletea model for the dashboard.
type Model struct {
	// Data.
	cfg         config.Config
	pp          paths.ProjectPaths
	collections map[string]project.Collection
	timeline    []project.TimelineEntry
	order       playback.Order // the resolved playback order; mirrors timeline 1:1 (playback.Placements)
	cacheIdx    *cache.Index
	renderState *state.RenderState

	// Sorted collection names (for view ordering).
	collectionNames []string

	// View names: ["Timeline", "Songs", "Interstitials", ...]
	viewNames []string

	// Active view index (0 = timeline).
	activeView int

	// Sub-views.
	timelineView    timelineView
	collectionViews []collectionView
	cacheView       cacheView
	toolsView       toolsView

	// Status summaries per collection.
	summaries map[string]collectionSummary

	// Cache status per row (for timeline dots).
	cacheStatus map[string]string

	// srcCache memoizes source-path resolution for the life of this loaded
	// state. buildCacheStatus walks every collection, so a gesture touching
	// only songs still resolves every interstitial's source — and a plan's
	// local links commonly sit on a network mount where each cold stat costs
	// hundreds of milliseconds.
	srcCache *sourceCache

	// Tool warning text (empty = no warning).
	toolWarning string

	// Terminal size.
	termWidth  int
	termHeight int

	// Animation.
	tick int

	// Interaction state.
	mode       interactionMode
	input      textInput
	deleteDesc string // description of item to delete, shown in confirm prompt
	statusMsg  string // transient status message (e.g. error from write)

	// Inline edit state.
	editFieldIdx int    // which column is being edited (index into collectionView.columns)
	editValue    string // current edit buffer
	editOriginal string // original value before edit started
	editCursor   int    // caret position within editValue

	// Add-clip slot state.
	addBuffer string // paste/typed buffer for the active add-clip slot
	addCursor int    // caret position within addBuffer
	addCvIdx  int    // which collection view owns the active add slot

	// Overlay state.
	overlay           overlayKind
	toolStatuses      []ToolStatus
	doctorOverlay     *cacheDoctorOverlay
	doctorInstanceSeq int // incremented each time a doctor overlay is opened; stamped onto the overlay and every in-flight requery it dispatches

	// Tool update queue. `U` fills it; each toolUpdateDoneMsg pops the next
	// one, so package managers never run two at a time on the same terminal.
	toolUpdateQueue []ToolStatus

	job dashboardJobState

	// pendingAutoRerenders holds rows that went stale from an edit while a
	// render job was already active; drained once that job completes.
	pendingAutoRerenders []pendingAutoRerender
}

type pendingAutoRerender struct {
	cvIdx    int
	rowIndex int
}

type dashboardJobState struct {
	active bool
	label  string
	events chan dashboardJobEvent
}

type dashboardJobEvent any

type jobRowStatusEvent struct {
	collectionIdx int
	rowIndex      int
	status        string
}

type jobCollectionStatusEvent struct {
	collectionIdx int
	status        string
}

type jobCacheRowStatusEvent struct {
	identifier string
	status     string
}

type jobCacheStatusEvent struct {
	status string
}

type jobCompletedEvent struct {
	label string
	err   error
}

type collectionSummary struct {
	Total        int
	Cached       int
	CacheMissing int
	Rendered     int
	Stale        int
	Missing      int
}

// positions is the model's lookup from (collection, row id) to 1-based
// playback position, rebuilt from the order the model already holds. Every
// surface that computes a segment filename needs it, because the filename
// template may embed the position.
func (m Model) positions() playback.PositionIndex {
	return playback.NewPositionIndex(m.order, m.collections)
}

// NewModel creates the dashboard model from loaded project data.
func NewModel(cfg config.Config, pp paths.ProjectPaths, collections map[string]project.Collection, timeline []project.TimelineEntry, idx *cache.Index, rs *state.RenderState, toolWarning string, toolStatuses []ToolStatus) Model {
	// Sort collection names.
	names := make([]string, 0, len(collections))
	for name := range collections {
		names = append(names, name)
	}
	sort.Strings(names)

	// Build view names: Timeline + collections + Cache + Tools.
	viewNames := make([]string, 0, 3+len(names))
	viewNames = append(viewNames, "timeline")
	viewNames = append(viewNames, names...)
	viewNames = append(viewNames, "cache", "tools")

	// Resolve the playback order once here: every surface that computes a
	// segment filename needs the row's playback position, because the
	// filename template may embed it.
	order, _, _ := playback.ResolveOrder(pp.Root, cfg, collections)
	pos := playback.NewPositionIndex(order, collections)

	// One memo for the whole load: every surface below resolves the same
	// rows' sources, and on a mounted share each cold stat costs real time.
	srcCache := newSourceCache()

	// Build collection views.
	collViews := make([]collectionView, len(names))
	for i, name := range names {
		collViews[i] = newCollectionView(collections[name], pp, cfg, pos, idx, rs, srcCache)
	}

	// Build summaries and cache status.
	summaries := buildSummaries(collections, names, idx, pp, cfg, pos, rs, srcCache)
	cacheStatus := buildCacheStatus(cfg, collections, pos, idx, pp, srcCache)

	m := Model{
		cfg:             cfg,
		pp:              pp,
		collections:     collections,
		timeline:        timeline,
		cacheIdx:        idx,
		renderState:     rs,
		collectionNames: names,
		viewNames:       viewNames,
		timelineView:    newTimelineView(cfg, timeline, collections, names, pp.Root),
		collectionViews: collViews,
		summaries:       summaries,
		cacheStatus:     cacheStatus,
		srcCache:        srcCache,
		toolWarning:     toolWarning,
		toolStatuses:    toolStatuses,
		cacheView:       newCacheView(cfg, idx, buildCollectionLinks(collections)),
		toolsView:       newToolsView(toolStatuses),
	}

	// Resolve the playback order through the same function `finalize` uses
	// (playback.ResolveOrder / playback.Placements, per ADR 0003), so the
	// panel's order field and lock state agree with what a render would
	// actually produce.
	m = syncPlaybackOrder(m)

	return m
}

// viewKind returns what type of view is at the given index.
func (m Model) viewKind(idx int) string {
	if idx == 0 {
		return "timeline"
	}
	if idx >= 1 && idx <= len(m.collectionNames) {
		return "collection"
	}
	if idx == len(m.collectionNames)+1 {
		return "cache"
	}
	if idx == len(m.collectionNames)+2 {
		return "tools"
	}
	return ""
}

// collectionViewIndex returns the collection view slice index for the given active view.
func (m Model) collectionViewIndex() int {
	return m.activeView - 1
}

func (m Model) toolStatus(name string) (ToolStatus, bool) {
	for _, status := range m.toolStatuses {
		if strings.EqualFold(status.Name, name) {
			return status, true
		}
	}
	return ToolStatus{}, false
}

func (m Model) vlcPath() string {
	status, ok := m.toolStatus("vlc")
	if !ok {
		return ""
	}
	return status.Path
}

func (m Model) vlcAvailable() bool {
	return m.vlcPath() != ""
}

func (m Model) setCollectionRowNote(cvIdx int, rowIndex int, note string) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	if m.collectionViews[cvIdx].rowStatus == nil {
		m.collectionViews[cvIdx].rowStatus = make(map[int]string)
	}
	if m.collectionViews[cvIdx].rowStatusUntil == nil {
		m.collectionViews[cvIdx].rowStatusUntil = make(map[int]int)
	}
	m.collectionViews[cvIdx].rowStatus[rowIndex] = "note:" + note
	m.collectionViews[cvIdx].rowStatusUntil[rowIndex] = m.tick + 14
	return m
}

func (m Model) setCollectionRowStatus(cvIdx int, rowIndex int, status string) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	if m.collectionViews[cvIdx].rowStatus == nil {
		m.collectionViews[cvIdx].rowStatus = make(map[int]string)
	}
	if m.collectionViews[cvIdx].rowStatusUntil == nil {
		m.collectionViews[cvIdx].rowStatusUntil = make(map[int]int)
	}
	m.collectionViews[cvIdx].rowStatus[rowIndex] = strings.TrimSpace(status)
	delete(m.collectionViews[cvIdx].rowStatusUntil, rowIndex)
	return m
}

func (m Model) setCollectionCursorNote(cvIdx int, note string) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		m.statusMsg = note
		return m
	}
	v := m.collectionViews[cvIdx]
	if v.cursor < 0 || v.cursor >= len(v.rows) {
		m.statusMsg = note
		return m
	}
	return m.setCollectionRowNote(cvIdx, v.rows[v.cursor].Index, note)
}

func (m Model) setCacheRowNote(identifier string, note string) Model {
	if strings.TrimSpace(identifier) == "" {
		return m
	}
	if m.cacheView.rowStatus == nil {
		m.cacheView.rowStatus = make(map[string]string)
	}
	if m.cacheView.rowStatusUntil == nil {
		m.cacheView.rowStatusUntil = make(map[string]int)
	}
	m.cacheView.rowStatus[identifier] = "note:" + note
	m.cacheView.rowStatusUntil[identifier] = m.tick + 14
	return m
}

func (m Model) setCacheCursorNote(note string) Model {
	entries := m.cacheView.entries()
	if m.cacheView.cursor < 0 || m.cacheView.cursor >= len(entries) {
		m.statusMsg = note
		return m
	}
	return m.setCacheRowNote(entries[m.cacheView.cursor].Identifier, note)
}

func (m Model) setTimelineSequenceNote(seqIdx int, note string) Model {
	if seqIdx < 0 || seqIdx >= len(m.timelineView.sequence) {
		m.statusMsg = note
		return m
	}
	if m.timelineView.seqStatus == nil {
		m.timelineView.seqStatus = make(map[int]string)
	}
	if m.timelineView.seqStatusUntil == nil {
		m.timelineView.seqStatusUntil = make(map[int]int)
	}
	m.timelineView.seqStatus[seqIdx] = "note:" + note
	m.timelineView.seqStatusUntil[seqIdx] = m.tick + 14
	return m
}

// setToolNote attaches a transient note to one tool by name, so it renders
// beneath that tool regardless of where the cursor is or how a re-detect
// reorders the list. Pass an empty tool name to fall back to the status line.
func (m Model) setToolNote(tool, note string) Model {
	if strings.TrimSpace(tool) == "" {
		m.statusMsg = note
		return m
	}
	if m.toolsView.rowStatus == nil {
		m.toolsView.rowStatus = make(map[string]string)
	}
	if m.toolsView.rowStatusUntil == nil {
		m.toolsView.rowStatusUntil = make(map[string]int)
	}
	m.toolsView.rowStatus[tool] = "note:" + note
	m.toolsView.rowStatusUntil[tool] = m.tick + 14
	return m
}

func (m Model) expireTransientRowNotes() Model {
	for seqIdx, until := range m.timelineView.seqStatusUntil {
		if until > m.tick {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(m.timelineView.seqStatus[seqIdx]), "note:") {
			delete(m.timelineView.seqStatus, seqIdx)
		}
		delete(m.timelineView.seqStatusUntil, seqIdx)
	}
	for i := range m.collectionViews {
		for rowIndex, until := range m.collectionViews[i].rowStatusUntil {
			if until > m.tick {
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(m.collectionViews[i].rowStatus[rowIndex]), "note:") {
				delete(m.collectionViews[i].rowStatus, rowIndex)
			}
			delete(m.collectionViews[i].rowStatusUntil, rowIndex)
		}
	}
	for identifier, until := range m.cacheView.rowStatusUntil {
		if until > m.tick {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(m.cacheView.rowStatus[identifier]), "note:") {
			delete(m.cacheView.rowStatus, identifier)
		}
		delete(m.cacheView.rowStatusUntil, identifier)
	}
	for tool, until := range m.toolsView.rowStatusUntil {
		if until > m.tick {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(m.toolsView.rowStatus[tool]), "note:") {
			delete(m.toolsView.rowStatus, tool)
		}
		delete(m.toolsView.rowStatusUntil, tool)
	}
	return m
}

func scheduleDashTick() tea.Cmd {
	return tea.Tick(150*time.Millisecond, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

// Init satisfies tea.Model.
func (m Model) Init() tea.Cmd {
	return scheduleDashTick()
}

// Update satisfies tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.termWidth = msg.Width
		m.termHeight = msg.Height
		m.timelineView.termWidth = msg.Width
		m.timelineView.termHeight = msg.Height
		for i := range m.collectionViews {
			m.collectionViews[i].termWidth = msg.Width
			m.collectionViews[i].termHeight = msg.Height
			m.collectionViews[i].tick = m.tick
		}
		m.cacheView.termWidth = msg.Width
		m.cacheView.termHeight = msg.Height
		m.toolsView.termWidth = msg.Width
		m.toolsView.termHeight = msg.Height
		if m.doctorOverlay != nil {
			m.doctorOverlay.termWidth = msg.Width
			m.doctorOverlay.termHeight = msg.Height
		}
		return m, nil

	case tickMsg:
		m.tick++
		for i := range m.collectionViews {
			m.collectionViews[i].tick = m.tick
		}
		m.toolsView.tick = m.tick
		if m.doctorOverlay != nil {
			m.doctorOverlay.tick = m.tick
		}
		m = m.expireTransientRowNotes()
		m = m.drainJobEvents()
		return m, scheduleDashTick()

	case renderDoneMsg:
		if msg.err != nil {
			m.statusMsg = fmt.Sprintf("Render error: %v", msg.err)
		} else if msg.status != "" {
			m.statusMsg = msg.status
		}
		m = reloadState(m)
		return m, nil

	case libraryMatchDoneMsg:
		m = reloadState(m)
		if msg.err != nil {
			m.statusMsg = fmt.Sprintf("Library match: %v", msg.err)
		} else {
			m.statusMsg = "Library match finished"
		}
		return m, nil

	case finalizeDoneMsg:
		if msg.err != nil {
			m.statusMsg = fmt.Sprintf("Finalize error: %v", msg.err)
		}
		m = reloadState(m)
		m.timelineView.concatPath, m.timelineView.concatExists, m.timelineView.concatSize, m.timelineView.concatModTime = findConcatOutput(m.pp.Root)
		return m, nil

	case toolUpdateDoneMsg:
		return m.advanceToolUpdates(msg)

	case toolsRefreshedMsg:
		if msg.statuses != nil {
			m.toolStatuses = msg.statuses
			m.toolWarning = msg.warning
			m.toolsView.tools = msg.statuses
			if m.toolsView.cursor >= len(msg.statuses) {
				m.toolsView.cursor = max(len(msg.statuses)-1, 0)
			}
			if m.statusMsg == "Refreshing tool status…" {
				m.statusMsg = ""
			}
		}
		return m, nil

	case fetchDoneMsg:
		if msg.err != nil {
			m.statusMsg = fmt.Sprintf("Fetch error: %v", msg.err)
		} else {
			m.statusMsg = msg.status
		}
		m = reloadState(m)
		return m, nil

	case metadataProbeMsg:
		cvIdx := msg.collectionIdx
		if cvIdx >= 0 && cvIdx < len(m.collectionViews) {
			v := m.collectionViews[cvIdx]
			// Captured before writeCollection runs below: writeCollection
			// merges data-present fields into coll.Headers (MergeHeaders), so
			// fetching coll after that call would make collectionHasField
			// true for fields the collection never declared.
			origColl := m.collections[m.collectionNames[cvIdx]]
			// Find the target row by matching the link URL, not by index.
			// This is safe against add/delete races that shift row positions.
			rowFound := false
			rowIndex := 0
			sliceIdx := 0
			for ri := range v.rows {
				if strings.TrimSpace(v.rows[ri].Link) == msg.link {
					rowIndex = v.rows[ri].Index
					sliceIdx = ri
					if msg.err == nil {
						coll := origColl
						if msg.title != "" && collectionHasField(coll, "title") {
							v.rows[ri].CustomFields["title"] = msg.title
						}
						if msg.artist != "" && collectionHasField(coll, "artist") {
							v.rows[ri].CustomFields["artist"] = msg.artist
						}
					}
					rowFound = true
					break
				}
			}
			if rowFound && msg.err == nil {
				m.collectionViews[cvIdx] = v
				collName := m.collectionNames[cvIdx]
				m.collectionViews[cvIdx].columns = discoverColumns(v.rows, m.collections[collName].Headers)
				m = writeCollection(m, cvIdx)
				m = maybeAutoRenderRow(m, cvIdx, rowIndex)
			}
			if rowFound {
				if msg.err != nil {
					m = m.setCollectionRowNote(cvIdx, rowIndex, fmt.Sprintf("probe failed: %v", msg.err))
				} else {
					note := strings.Trim(strings.Join([]string{msg.title, msg.artist}, " - "), " -")
					if note == "" {
						note = "metadata updated"
					}
					m = m.setCollectionRowNote(cvIdx, rowIndex, note)
				}
				// Probe completion mirrors the add-time bridge: if title or
				// artist is still empty, flow into inline edit on the first
				// such field. Never stomp a mode the user is already in.
				if m.mode == modeNormal {
					if fieldIdx, ok := firstEmptyImportantField(m.collectionViews[cvIdx], sliceIdx); ok {
						if collectionHasField(origColl, m.collectionViews[cvIdx].columns[fieldIdx].field) {
							m = m.enterInlineEditOn(cvIdx, sliceIdx, fieldIdx)
						}
					}
				}
			} else if msg.err != nil {
				m.statusMsg = fmt.Sprintf("Probe failed: %v", msg.err)
			}
		}
		return m, nil

	case doctorRequeryDoneMsg:
		if m.doctorOverlay != nil && m.doctorOverlay.instance == msg.instance && m.doctorOverlay.requeryID == msg.identifier {
			if msg.err != nil {
				m.doctorOverlay.requerying = false
				m.doctorOverlay.requeryID = ""
				m.statusMsg = fmt.Sprintf("Requery failed: %v", msg.err)
			} else {
				normCfg := cache.LoadNormalizationConfig()
				m.doctorOverlay.applyRequery(msg.identifier, msg.info, normCfg)
			}
		}
		return m, nil

	case editorDoneMsg:
		if msg.err != nil {
			m.statusMsg = fmt.Sprintf("Editor error: %v", msg.err)
		} else {
			m = reloadCollection(m, msg.collectionIdx)
		}
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Clear transient status on any keypress.
	if !m.job.active {
		m.statusMsg = ""
	}

	// Overlay input handling.
	if m.overlay != overlayNone {
		if m.overlay == overlayDoctor && m.doctorOverlay != nil {
			if isRequeryKey(msg) && !m.doctorOverlay.requerying {
				return m.startDoctorRequery()
			}
			done, applyNow := m.doctorOverlay.handleKey(msg)
			if applyNow {
				m = m.applyCurrentDoctorEntry()
			}
			if done {
				m.overlay = overlayNone
				m.doctorOverlay = nil
			}
			return m, nil
		}
		// Non-input overlay (help). q/Esc/Ctrl+C quit so the root-level
		// contract holds anywhere text input is not active; `?` closes it.
		key := msg.String()
		switch key {
		case "ctrl+c", "esc", "escape", "q":
			return m, tea.Quit
		case "?":
			m.overlay = overlayNone
		}
		return m, nil
	}

	// Route based on interaction mode.
	switch m.mode {
	case modeInput:
		return m.handleInputKey(msg)
	case modeConfirmDelete:
		return m.handleConfirmDeleteKey(msg)
	case modeInlineEdit:
		return m.handleInlineEditKey(msg)
	case modeCacheInlineEdit:
		return m.handleCacheInlineEditKey(msg)
	case modeAddClip:
		return m.handleAddClipKey(msg)
	case modeAddCache:
		return m.handleAddCacheKey(msg)
	}

	if m.job.active {
		key := msg.String()
		switch key {
		case "ctrl+c", "esc", "q":
			return m, tea.Quit
		default:
			return m, nil
		}
	}

	key := msg.String()

	// Cycle mode is modal, and every other key is swallowed while it is up.
	// It has to claim ←/→ (otherwise view switching) and Enter/Esc (otherwise
	// quit) ahead of the global bindings, or the gesture could never reach the
	// keys it is defined in terms of — and swallowing the rest is what makes
	// "nothing is written until Enter" true: no other key can leave the mode,
	// so none of them can decide the pending edit's fate by accident. Ctrl+C
	// still quits, because a modal state must never be able to trap the user.
	// A marked slot takes Esc before the global quit binding, so cancelling a
	// pending swap does not also quit the dashboard. Unlike cycle mode this
	// claims nothing else: ↑/↓ have to keep moving the cursor, since naming
	// the partner is the whole gesture.
	if key == "esc" && m.activeView == 0 && m.timelineView.marked {
		m.timelineView.marked = false
		m.timelineView.orderNote = ""
		return m, nil
	}

	if m.activeView == 0 && m.timelineView.cycling {
		switch key {
		case "left":
			return m.handleOrderCycle(m.timelineView, -1)
		case "right":
			return m.handleOrderCycle(m.timelineView, +1)
		case "enter", "s":
			return m.commitOrderCycle(), nil
		case "esc":
			return m.cancelOrderCycle(), nil
		case "ctrl+c":
			return m, tea.Quit
		}
		return m, nil
	}

	// The tools view claims r/u/U and cursor movement before the global
	// bindings, because `u` updates a tool here and refreshes from disk
	// everywhere else.
	if m.viewKind(m.activeView) == "tools" {
		switch key {
		case "r", "u", "U", "up", "down", "j", "k":
			return m.handleToolsKey(key)
		}
	}

	// Global keys.
	switch key {
	case "ctrl+c", "esc", "q":
		return m, tea.Quit
	case "?":
		m.overlay = overlayHelp
		return m, nil
	case "o":
		name, args := revealCommand(m.pp.Root)
		_ = execCommand(name, args...).Start()
		return m, nil
	case "u", "ctrl+r":
		return m.refreshFromDisk(), nil
	}

	// Left/right arrow keys cycle through views. Deliberately not h/l: the
	// playback order panel binds l to lock, and one key cannot have two owners.
	switch key {
	case "right":
		m.activeView = (m.activeView + 1) % len(m.viewNames)
		return m, nil
	case "left":
		m.activeView = (m.activeView - 1 + len(m.viewNames)) % len(m.viewNames)
		return m, nil
	}

	// Number key view switching (1-9).
	if len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
		idx := int(key[0] - '1')
		if idx < len(m.viewNames) {
			m.activeView = idx
			return m, nil
		}
	}

	// Delegate to active view.
	switch m.viewKind(m.activeView) {
	case "timeline":
		return m.handleTimelineKeyWithMutations(msg)
	case "collection":
		return m.handleCollectionKeyWithMutations(m.collectionViewIndex(), msg)
	case "cache":
		return m.handleCacheKey(msg)
	}

	return m, nil
}

func (m Model) handleInputKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	ti, result := m.input.update(msg)
	m.input = ti

	if result.cancelled {
		m.mode = modeNormal
		return m, nil
	}

	if result.submitted {
		m.mode = modeNormal
		return m.processAddRow(result.value)
	}

	return m, nil
}

func (m Model) handleConfirmDeleteKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	m = m.clearConfirmDeletePrompts()
	switch key {
	case "y", "Y", "enter":
		m.mode = modeNormal
		if m.viewKind(m.activeView) == "cache" {
			return m.processDeleteCacheEntry()
		}
		if m.activeView == 0 {
			return m.processDeleteTimelineOutput(), nil
		}
		return m.processDeleteRow()
	default:
		m.mode = modeNormal
		return m, nil
	}
}

// clearConfirmDeletePrompts wipes the inline "Delete ...? [y/n]" text from
// every view so the prompt doesn't linger after confirm/cancel.
func (m Model) clearConfirmDeletePrompts() Model {
	m.timelineView.confirmDelete = ""
	m.cacheView.confirmDelete = ""
	for i := range m.collectionViews {
		m.collectionViews[i].confirmDelete = ""
	}
	return m
}

func (m Model) handleInlineEditKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	cvIdx := m.activeView - 1
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		m.mode = modeNormal
		return m, nil
	}

	v := m.collectionViews[cvIdx]
	cols := v.columns
	if len(cols) == 0 || len(v.rows) == 0 {
		m.mode = modeNormal
		return m, nil
	}

	// Helper to commit the current field value.
	commitField := func() {
		field := cols[m.editFieldIdx].field
		v.rows[v.cursor].CustomFields[field] = m.editValue
		// Also update StartRaw if editing start_time.
		if field == "start_time" {
			v.rows[v.cursor].StartRaw = m.editValue
		}
		if field == "link" {
			v.rows[v.cursor].Link = m.editValue
		}
		m.collectionViews[cvIdx] = v
	}

	switch msg.Type {
	case tea.KeyEscape:
		field := cols[m.editFieldIdx].field
		v.rows[v.cursor].CustomFields[field] = m.editOriginal
		if field == "link" {
			v.rows[v.cursor].Link = m.editOriginal
		}
		v.editing = false
		v.editHint = ""
		m.collectionViews[cvIdx] = v
		m.mode = modeNormal
		return m, nil

	case tea.KeyEnter:
		field := cols[m.editFieldIdx].field
		editedRowIndex := v.rows[v.cursor].Index
		commitField()
		m, cmd := m.applyCommittedLinkLookup(cvIdx, v.cursor, field, m.editOriginal, m.editValue)
		v.editing = false
		v.editHint = ""
		m.collectionViews[cvIdx] = v
		m.mode = modeNormal
		m = writeCollection(m, cvIdx)
		m = reResolve(m)
		m = maybeAutoRenderRow(m, cvIdx, editedRowIndex)
		if field != "link" || cmd == nil {
			m = m.setCollectionRowNote(cvIdx, v.rows[v.cursor].Index, "saved")
		}
		return m, cmd

	case tea.KeyRight:
		if m.editCursor < len(m.editValue) {
			_, size := utf8.DecodeRuneInString(m.editValue[m.editCursor:])
			m.editCursor += size
		}
		v.editFieldIdx = m.editFieldIdx
		v.editValue = m.editValue
		v.editCursor = m.editCursor
		m.collectionViews[cvIdx] = v
		return m, nil

	case tea.KeyLeft:
		if m.editCursor > 0 {
			_, size := utf8.DecodeLastRuneInString(m.editValue[:m.editCursor])
			m.editCursor -= size
		}
		v.editFieldIdx = m.editFieldIdx
		v.editValue = m.editValue
		v.editCursor = m.editCursor
		m.collectionViews[cvIdx] = v
		return m, nil

	case tea.KeyDown:
		field := cols[m.editFieldIdx].field
		editedRowIndex := v.rows[v.cursor].Index
		commitField()
		m, cmd := m.applyCommittedLinkLookup(cvIdx, v.cursor, field, m.editOriginal, m.editValue)
		m = writeCollection(m, cvIdx)
		m = maybeAutoRenderRow(m, cvIdx, editedRowIndex)
		v = m.collectionViews[cvIdx]
		if v.cursor < len(v.rows)-1 {
			v.cursor++
			v.autoScroll()
		}
		m.collectionViews[cvIdx] = v
		m = m.loadInlineEditField(cvIdx)
		m = m.refreshInlineEditHint(cvIdx)
		return m, cmd

	case tea.KeyUp:
		field := cols[m.editFieldIdx].field
		editedRowIndex := v.rows[v.cursor].Index
		commitField()
		m, cmd := m.applyCommittedLinkLookup(cvIdx, v.cursor, field, m.editOriginal, m.editValue)
		m = writeCollection(m, cvIdx)
		m = maybeAutoRenderRow(m, cvIdx, editedRowIndex)
		v = m.collectionViews[cvIdx]
		if v.cursor > 0 {
			v.cursor--
			v.autoScroll()
		}
		m.collectionViews[cvIdx] = v
		m = m.loadInlineEditField(cvIdx)
		m = m.refreshInlineEditHint(cvIdx)
		return m, cmd

	case tea.KeyBackspace:
		if msg.Alt {
			// Alt+Backspace: delete word backward, preserving trailing spaces
			if m.editCursor > 0 && len(m.editValue) > 0 {
				startPos := deleteWordBackward(m.editValue, m.editCursor)
				// Find where trailing spaces start to avoid deleting them
				endPos := m.editCursor
				for endPos > startPos && (m.editValue[endPos-1] == ' ' || m.editValue[endPos-1] == '\t') {
					endPos--
				}
				m.editValue = m.editValue[:startPos] + m.editValue[endPos:]
				m.editCursor = startPos
			}
		} else {
			// Regular backspace: delete single character
			if m.editCursor > 0 && len(m.editValue) > 0 {
				_, size := utf8.DecodeLastRuneInString(m.editValue[:m.editCursor])
				m.editValue = m.editValue[:m.editCursor-size] + m.editValue[m.editCursor:]
				m.editCursor -= size
			}
		}
		m.collectionViews[cvIdx].editValue = m.editValue
		m.collectionViews[cvIdx].editCursor = m.editCursor
		m = m.refreshInlineEditHint(cvIdx)
		return m, nil

	case tea.KeyCtrlU:
		// Unix-style kill-to-start-of-line: drop everything before the cursor.
		m.editValue = m.editValue[m.editCursor:]
		m.editCursor = 0
		m.collectionViews[cvIdx].editValue = m.editValue
		m.collectionViews[cvIdx].editCursor = m.editCursor
		m = m.refreshInlineEditHint(cvIdx)
		return m, nil

	case tea.KeyRunes:
		ch := string(msg.Runes)
		m.editValue = m.editValue[:m.editCursor] + ch + m.editValue[m.editCursor:]
		m.editCursor += len(ch)
		m.collectionViews[cvIdx].editValue = m.editValue
		m.collectionViews[cvIdx].editCursor = m.editCursor
		m = m.refreshInlineEditHint(cvIdx)
		return m, nil

	case tea.KeySpace:
		m.editValue = m.editValue[:m.editCursor] + " " + m.editValue[m.editCursor:]
		m.editCursor++
		m.collectionViews[cvIdx].editValue = m.editValue
		m.collectionViews[cvIdx].editCursor = m.editCursor
		m = m.refreshInlineEditHint(cvIdx)
		return m, nil

	case tea.KeyTab:
		field := cols[m.editFieldIdx].field
		commitField()
		m, cmd := m.applyCommittedLinkLookup(cvIdx, v.cursor, field, m.editOriginal, m.editValue)
		m.editFieldIdx++
		if m.editFieldIdx >= len(cols) {
			m.editFieldIdx = 0
		}
		m = m.loadInlineEditField(cvIdx)
		m = m.refreshInlineEditHint(cvIdx)
		return m, cmd

	case tea.KeyShiftTab:
		field := cols[m.editFieldIdx].field
		commitField()
		m, cmd := m.applyCommittedLinkLookup(cvIdx, v.cursor, field, m.editOriginal, m.editValue)
		m.editFieldIdx--
		if m.editFieldIdx < 0 {
			m.editFieldIdx = len(cols) - 1
		}
		m = m.loadInlineEditField(cvIdx)
		m = m.refreshInlineEditHint(cvIdx)
		return m, cmd

	case tea.KeyHome, tea.KeyCtrlA:
		m.editCursor = 0
		m.collectionViews[cvIdx].editCursor = 0
		return m, nil

	case tea.KeyEnd, tea.KeyCtrlE:
		m.editCursor = len(m.editValue)
		m.collectionViews[cvIdx].editCursor = m.editCursor
		return m, nil
	}

	if msg.String() == "ctrl+r" {
		field := cols[m.editFieldIdx].field
		if field != "link" {
			return m, nil
		}
		commitField()
		return m.startInlineLinkProbe(cvIdx, v.cursor)
	}

	return m, nil
}

func (m Model) loadInlineEditField(cvIdx int) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	v := m.collectionViews[cvIdx]
	if v.cursor < 0 || v.cursor >= len(v.rows) || m.editFieldIdx < 0 || m.editFieldIdx >= len(v.columns) {
		return m
	}
	field := v.columns[m.editFieldIdx].field
	m.editValue = v.rows[v.cursor].CustomFields[field]
	m.editOriginal = m.editValue
	m.editCursor = len(m.editValue)
	v.editFieldIdx = m.editFieldIdx
	v.editValue = m.editValue
	v.editCursor = m.editCursor
	m.collectionViews[cvIdx] = v
	return m
}

func (m Model) refreshInlineEditHint(cvIdx int) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	v := m.collectionViews[cvIdx]
	v.editHint = ""
	if !v.editing || v.cursor < 0 || v.cursor >= len(v.rows) {
		m.collectionViews[cvIdx] = v
		return m
	}

	field := ""
	if m.editFieldIdx >= 0 && m.editFieldIdx < len(v.columns) {
		field = v.columns[m.editFieldIdx].field
	}
	switch field {
	case "link":
		link := strings.TrimSpace(m.editValue)
		if link != "" {
			lookup := m.cacheLookupFor(cvIdx)
			if match, ok := findCachedSongByLink(m.cacheIdx, link, lookup); ok {
				_ = match
				v.editHint = "cached"
			} else if isURL(link) && strings.TrimSpace(v.rowStatus[v.rows[v.cursor].Index]) != "probing" {
				v.editHint = "Unknown link. Press Ctrl+R to probe metadata."
			}
		}
	}

	m.collectionViews[cvIdx] = v
	return m
}

func (m Model) applyCommittedLinkLookup(cvIdx, rowIdx int, field string, previousValue string, currentValue string) (Model, tea.Cmd) {
	if field != "link" || strings.TrimSpace(previousValue) == strings.TrimSpace(currentValue) {
		return m, nil
	}
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m, nil
	}
	v := m.collectionViews[cvIdx]
	if rowIdx < 0 || rowIdx >= len(v.rows) {
		return m, nil
	}

	link := cleanYouTubeURL(strings.TrimSpace(currentValue))
	collName := m.collectionNames[cvIdx]
	v.rows[rowIdx].Link = link
	v.rows[rowIdx].CustomFields[collectionLinkHeader(m.collections[collName])] = link
	m.collectionViews[cvIdx] = v

	lookup := m.cacheLookupFor(cvIdx)
	if match, ok := findCachedSongByLink(m.cacheIdx, link, lookup); ok {
		applySuggestionToRow(m.collections[collName], &m.collectionViews[cvIdx].rows[rowIdx], match)
		m = m.setCollectionRowNote(cvIdx, v.rows[rowIdx].Index, fmt.Sprintf("recognized cached link %s", link))
		return m, nil
	}
	return m, nil
}

func (m Model) startInlineLinkProbe(cvIdx, rowIdx int) (tea.Model, tea.Cmd) {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m, nil
	}
	v := m.collectionViews[cvIdx]
	if rowIdx < 0 || rowIdx >= len(v.rows) {
		return m, nil
	}
	link := cleanYouTubeURL(strings.TrimSpace(v.rows[rowIdx].Link))
	if !isURL(link) {
		m = m.setCollectionRowNote(cvIdx, v.rows[rowIdx].Index, "link is not a URL")
		return m, nil
	}
	collName := m.collectionNames[cvIdx]
	v.rows[rowIdx].Link = link
	v.rows[rowIdx].CustomFields[collectionLinkHeader(m.collections[collName])] = link
	if v.editing && m.editFieldIdx >= 0 && m.editFieldIdx < len(v.columns) && v.columns[m.editFieldIdx].field == "link" {
		m.editValue = link
		m.editCursor = len(link)
		v.editValue = link
		v.editCursor = len(link)
	}
	m.collectionViews[cvIdx] = v
	m = writeCollection(m, cvIdx)
	m = reResolve(m)
	rowIndex := m.collectionViews[cvIdx].rows[rowIdx].Index
	m = m.setCollectionRowStatus(cvIdx, rowIndex, "probing")
	return m, probeMetadata(link, cvIdx)
}

// handleAddClipKey drives the persistent Add Clip slot.
func (m Model) handleAddClipKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	cvIdx := m.addCvIdx
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		m.mode = modeNormal
		return m, nil
	}

	switch msg.Type {
	case tea.KeyEscape:
		return m.cancelAddClip(), nil

	case tea.KeyEnter:
		trimmed := strings.TrimSpace(m.addBuffer)
		// A local video path wins over every other interpretation: it is neither
		// a cache-suggestion query nor CSV, even when the filename contains a
		// comma or the paste arrived quoted or backslash-escaped.
		if path, ok := resolveLocalVideoFile(trimmed); ok {
			if err := probeLocalVideoFile(path); err != nil {
				m = m.setCollectionCursorNote(cvIdx, fmt.Sprintf("%s: %v", path, err))
				m.resetAddClipInput(cvIdx, true)
				return m, nil
			}
			return m.addSingleCollectionRow(cvIdx, path)
		}
		if trimmed != "" && !isURL(trimmed) && !looksLikeBatchImport(trimmed) {
			lookup := m.cacheLookupFor(cvIdx)
			if suggestion, matched := m.selectedAddClipSuggestion(cvIdx, trimmed, lookup); matched {
				return m.addSuggestedCollectionRow(cvIdx, suggestion)
			}
			if looksLikeMissingPath(trimmed) {
				m = m.setCollectionCursorNote(cvIdx, fmt.Sprintf("no such video file: %s", normalizeLocalPath(trimmed)))
			} else {
				m = m.setCollectionCursorNote(cvIdx,
					fmt.Sprintf("no cached match for %q — paste a URL, a local video path, or pick a suggestion", trimmed))
			}
			m.resetAddClipInput(cvIdx, true)
			return m, nil
		}
		return m.dispatchAddBuffer(cvIdx, m.addBuffer)

	case tea.KeyTab:
		trimmed := strings.TrimSpace(m.addBuffer)
		lookup := m.cacheLookupFor(cvIdx)
		if suggestion, matched := m.selectedAddClipSuggestion(cvIdx, trimmed, lookup); matched && !isURL(trimmed) && !looksLikeBatchImport(trimmed) && !isLocalVideoFile(trimmed) {
			return m.addSuggestedCollectionRow(cvIdx, suggestion)
		}
		return m, nil

	case tea.KeyDown:
		if len(m.collectionViews[cvIdx].addSuggestions) > 0 {
			v := m.collectionViews[cvIdx]
			if v.addSelected < len(v.addSuggestions)-1 {
				v.addSelected++
			}
			m.collectionViews[cvIdx] = v
		}
		return m, nil

	case tea.KeyUp:
		if len(m.collectionViews[cvIdx].addSuggestions) > 0 {
			v := m.collectionViews[cvIdx]
			if v.addSelected > 0 {
				v.addSelected--
			}
			m.collectionViews[cvIdx] = v
		}
		return m, nil

	case tea.KeyRight:
		if m.addCursor < len(m.addBuffer) {
			m.addCursor++
		}
		m.syncAddClipBuffer(cvIdx)
		return m, nil

	case tea.KeyLeft:
		if m.addCursor > 0 {
			m.addCursor--
		}
		m.syncAddClipBuffer(cvIdx)
		return m, nil

	case tea.KeyBackspace:
		if m.addCursor > 0 && len(m.addBuffer) > 0 {
			m.addBuffer = m.addBuffer[:m.addCursor-1] + m.addBuffer[m.addCursor:]
			m.addCursor--
		}
		m.syncAddClipBuffer(cvIdx)
		m = m.refreshAddClipHint(cvIdx)
		return m, nil

	case tea.KeyCtrlU:
		// Unix-style kill-to-start-of-line: drop everything before the cursor.
		m.addBuffer = m.addBuffer[m.addCursor:]
		m.addCursor = 0
		m.syncAddClipBuffer(cvIdx)
		m = m.refreshAddClipHint(cvIdx)
		return m, nil

	case tea.KeyRunes:
		ch := string(msg.Runes)
		m.addBuffer = m.addBuffer[:m.addCursor] + ch + m.addBuffer[m.addCursor:]
		m.addCursor += len(ch)
		m.syncAddClipBuffer(cvIdx)
		m = m.refreshAddClipHint(cvIdx)
		return m, nil

	case tea.KeySpace:
		m.addBuffer = m.addBuffer[:m.addCursor] + " " + m.addBuffer[m.addCursor:]
		m.addCursor++
		m.syncAddClipBuffer(cvIdx)
		m = m.refreshAddClipHint(cvIdx)
		return m, nil
	}

	return m, nil
}

func (m Model) syncAddClipBuffer(cvIdx int) {
	if cvIdx >= 0 && cvIdx < len(m.collectionViews) {
		m.collectionViews[cvIdx].addBuffer = m.addBuffer
		m.collectionViews[cvIdx].addCursor = m.addCursor
	}
}

func (m Model) refreshAddClipHint(cvIdx int) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	v := m.collectionViews[cvIdx]
	v.addHint = ""
	v.addSuggestions = nil
	v.addSelected = 0
	v.addCursor = min(v.addCursor, len(v.addBuffer))
	trimmed := strings.TrimSpace(v.addBuffer)

	if trimmed != "" {
		lookup := m.cacheLookupFor(cvIdx)
		if looksLikeBatchImport(trimmed) {
			v.addHint = "Enter imports the pasted rows."
		} else if isURL(trimmed) {
			if match, ok := findCachedSongByLink(m.cacheIdx, cleanYouTubeURL(trimmed), lookup); ok {
				v.addHint = formatSuggestionHint("Known cached link. Enter adds:", []songSuggestion{match})
			} else {
				v.addHint = "Unknown link. Enter adds the row and auto-probes metadata."
			}
		} else {
			if suggestions := searchCachedSongs(m.cacheIdx, trimmed, lookup, maxAddSuggestions); len(suggestions) > 0 {
				v.addSuggestions = suggestions
				v.addSelected = min(v.addSelected, len(suggestions)-1)
			}
		}
	}

	m.collectionViews[cvIdx] = v
	return m
}

func (m *Model) resetAddClipInput(cvIdx int, keepFocus bool) {
	m.addBuffer = ""
	m.addCursor = 0
	if cvIdx >= 0 && cvIdx < len(m.collectionViews) {
		m.collectionViews[cvIdx].addFocus = keepFocus
		m.collectionViews[cvIdx].addBuffer = ""
		m.collectionViews[cvIdx].addCursor = 0
		m.collectionViews[cvIdx].addHint = ""
		m.collectionViews[cvIdx].addSuggestions = nil
		m.collectionViews[cvIdx].addSelected = 0
	}
}

// cancelAddClip returns to normal mode, clearing the slot focus.
func (m Model) cancelAddClip() Model {
	m.resetAddClipInput(m.addCvIdx, false)
	m.mode = modeNormal
	return m
}

// handleAddCacheKey drives the cache view's persistent add-slot: no
// suggestions or cache-lookup machinery, since the cache view IS the cache —
// but classifies the trimmed buffer as a
// URL, a bare YouTube ID, or a local file path and dispatches a background
// job through the same job-channel machinery fetch/render already use.
func (m Model) handleAddCacheKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.cacheView

	switch msg.Type {
	case tea.KeyEscape:
		return m.cancelAddCache(), nil

	case tea.KeyEnter:
		trimmed := strings.TrimSpace(v.addBuffer)
		if trimmed == "" {
			return m, nil
		}
		return m.dispatchAddCacheBuffer(trimmed)

	case tea.KeyRight:
		if v.addCursor < len(v.addBuffer) {
			v.addCursor++
		}
		m.cacheView = v
		return m, nil

	case tea.KeyLeft:
		if v.addCursor > 0 {
			v.addCursor--
		}
		m.cacheView = v
		return m, nil

	case tea.KeyBackspace:
		if v.addCursor > 0 && len(v.addBuffer) > 0 {
			v.addBuffer = v.addBuffer[:v.addCursor-1] + v.addBuffer[v.addCursor:]
			v.addCursor--
		}
		m.cacheView = v
		m = m.refreshAddCacheHint()
		return m, nil

	case tea.KeyCtrlU:
		// Unix-style kill-to-start-of-line: drop everything before the cursor.
		v.addBuffer = v.addBuffer[v.addCursor:]
		v.addCursor = 0
		m.cacheView = v
		m = m.refreshAddCacheHint()
		return m, nil

	case tea.KeyRunes:
		ch := string(msg.Runes)
		v.addBuffer = v.addBuffer[:v.addCursor] + ch + v.addBuffer[v.addCursor:]
		v.addCursor += len(ch)
		m.cacheView = v
		m = m.refreshAddCacheHint()
		return m, nil

	case tea.KeySpace:
		v.addBuffer = v.addBuffer[:v.addCursor] + " " + v.addBuffer[v.addCursor:]
		v.addCursor++
		m.cacheView = v
		m = m.refreshAddCacheHint()
		return m, nil
	}

	return m, nil
}

// refreshAddCacheHint updates the cache add-slot's trailing hint to reflect
// how the current buffer will be classified on Enter.
func (m Model) refreshAddCacheHint() Model {
	v := m.cacheView
	trimmed := strings.TrimSpace(v.addBuffer)
	switch {
	case trimmed == "":
		v.addHint = ""
	case isURL(trimmed):
		v.addHint = "Enter downloads and caches this URL."
	case cache.LooksLikeYouTubeID(trimmed):
		v.addHint = "Enter downloads this YouTube ID."
	case isLocalVideoFile(trimmed):
		v.addHint = "Enter registers this local file into the cache."
	default:
		v.addHint = "Not a URL, YouTube ID, or existing local file."
	}
	m.cacheView = v
	return m
}

// resetCacheAddInput clears the cache add-slot buffer, optionally keeping it
// focused so another entry can be typed immediately.
func (m *Model) resetCacheAddInput(keepFocus bool) {
	m.cacheView.addFocus = keepFocus
	m.cacheView.addBuffer = ""
	m.cacheView.addCursor = 0
	m.cacheView.addHint = ""
}

// cancelAddCache returns to normal mode, clearing the cache add-slot focus.
func (m Model) cancelAddCache() Model {
	m.resetCacheAddInput(false)
	m.mode = modeNormal
	return m
}

// dispatchAddCacheBuffer classifies the trimmed add-slot buffer and starts
// the matching background registration job. An unrecognized value stays in
// the add slot with an inline error so the user can correct it.
func (m Model) dispatchAddCacheBuffer(value string) (tea.Model, tea.Cmd) {
	if path, ok := resolveLocalVideoFile(value); ok {
		m.mode = modeNormal
		m.resetCacheAddInput(false)
		return m.startCacheAddJob("", path), nil
	}
	switch {
	case isURL(value):
		m.mode = modeNormal
		m.resetCacheAddInput(false)
		return m.startCacheAddJob(cleanYouTubeURL(value), ""), nil
	case cache.LooksLikeYouTubeID(value):
		m.mode = modeNormal
		m.resetCacheAddInput(false)
		return m.startCacheAddJob("https://www.youtube.com/watch?v="+value, ""), nil
	default:
		v := m.cacheView
		v.addHint = fmt.Sprintf("not a URL, YouTube ID, or existing local file: %s", value)
		m.cacheView = v
		return m, nil
	}
}

// startCacheAddJob dispatches a background job that registers a source into
// the project cache — either fetching rawURL (a URL or a YouTube-ID-derived
// watch URL) via cache.Service.Resolve, or registering filePath (a local
// video file) via cache.RegisterLocalFile. Exactly one of rawURL/filePath is
// set by the caller.
func (m Model) startCacheAddJob(rawURL, filePath string) Model {
	if m.job.active {
		return m
	}
	label := "Add to cache"
	m.cacheView.activity = "adding..."
	m.statusMsg = label + "..."
	events := make(chan dashboardJobEvent, 16)
	m.job = dashboardJobState{active: true, label: label, events: events}
	go runCacheAddJob(m.pp, rawURL, filePath, events)
	return m
}

func runCacheAddJob(pp paths.ProjectPaths, rawURL, filePath string, events chan<- dashboardJobEvent) {
	defer close(events)
	ctx := context.Background()
	logger := log.New(io.Discard, "", 0)

	svc, err := cache.NewService(ctx, pp, logger, nil)
	if err != nil {
		events <- jobCompletedEvent{label: "Add to cache", err: err}
		return
	}
	idx, err := cache.Load(pp)
	if err != nil {
		events <- jobCompletedEvent{label: "Add to cache", err: err}
		return
	}

	if filePath != "" {
		sourceURL := rawURL
		if sourceURL == "" {
			if id := cache.ExtractVideoIDFromFilename(filepath.Base(filePath)); id != "" {
				sourceURL = "https://www.youtube.com/watch?v=" + id
			}
		}
		if sourceURL == "" {
			events <- jobCompletedEvent{label: "Add to cache", err: fmt.Errorf("could not determine a source URL for %s — filename has no YouTube ID", filepath.Base(filePath))}
			return
		}

		events <- jobCacheStatusEvent{status: "registering " + filepath.Base(filePath) + "..."}
		result, err := cache.RegisterLocalFile(ctx, svc, pp, idx, cache.RegisterLocalFileParams{
			FilePath:  filePath,
			SourceURL: sourceURL,
			StatusFn:  func(s string) { events <- jobCacheStatusEvent{status: s} },
		})
		if err != nil {
			events <- jobCompletedEvent{label: "Add to cache", err: err}
			return
		}
		if result.AlreadyCached {
			events <- jobCompletedEvent{label: "Already cached: " + labelForCacheEntry(result.Entry), err: nil}
			return
		}
		events <- jobCacheRowStatusEvent{identifier: result.Entry.Identifier, status: "added"}
		events <- jobCompletedEvent{label: "Cached: " + labelForCacheEntry(result.Entry), err: nil}
		return
	}

	events <- jobCacheStatusEvent{status: "downloading..."}
	row := csvplan.Row{Index: 1, Link: rawURL}
	result, err := svc.Resolve(ctx, idx, row, cache.ResolveOptions{})
	if err != nil {
		events <- jobCompletedEvent{label: "Add to cache", err: err}
		return
	}
	if result.Updated {
		if err := cache.Save(pp, idx); err != nil {
			events <- jobCompletedEvent{label: "Add to cache", err: err}
			return
		}
	}
	if result.Status == cache.ResolveStatusCached || result.Status == cache.ResolveStatusMatched {
		events <- jobCompletedEvent{label: "Already cached: " + labelForCacheEntry(result.Entry), err: nil}
		return
	}
	events <- jobCacheRowStatusEvent{identifier: result.Entry.Identifier, status: "added"}
	events <- jobCompletedEvent{label: "Cached: " + labelForCacheEntry(result.Entry), err: nil}
}

// labelForCacheEntry returns a short human-readable label for a status
// message: the first non-empty of title/artist combo, title, or ID.
func labelForCacheEntry(e cache.Entry) string {
	title := strings.TrimSpace(e.Title)
	artist := strings.TrimSpace(e.Artist)
	switch {
	case title != "" && artist != "":
		return artist + " - " + title
	case title != "":
		return title
	case e.ID != "":
		return e.ID
	default:
		return filepath.Base(e.CachedPath)
	}
}

// dispatchAddBuffer inspects the buffered text and routes it to the appropriate
// import path: multi-line / CSV-ish → batch import; single URL or single line → one new row.
func (m Model) dispatchAddBuffer(cvIdx int, value string) (tea.Model, tea.Cmd) {
	value = strings.TrimSpace(value)
	if value == "" {
		return m.cancelAddClip(), nil
	}

	collName := m.collectionNames[cvIdx]
	coll := m.collections[collName]

	// A local video path is never a batch import, even when the filename
	// contains a comma.
	if path, ok := resolveLocalVideoFile(value); ok {
		return m.addSingleCollectionRow(cvIdx, path)
	}

	// Multi-line or CSV/TSV/YAML batch import.
	if looksLikeBatchImport(value) {
		rows, format, err := csvplan.ImportCollectionText(value, project.CollectionOptionsForConfig(coll))
		if err != nil {
			m = m.setCollectionCursorNote(cvIdx, fmt.Sprintf("import failed: %v", err))
			m.resetAddClipInput(cvIdx, true)
			return m, nil
		}
		deduped, skipped := project.DedupeImportedRows(coll, rows)
		coll = project.AppendCollectionRows(coll, deduped)
		if err := project.WriteCollectionPlan(coll); err != nil {
			m = m.setCollectionCursorNote(cvIdx, fmt.Sprintf("write error: %v", err))
			m.resetAddClipInput(cvIdx, true)
			return m, nil
		}
		m.collections[collName] = coll
		m = reloadCollection(m, cvIdx)
		if len(deduped) > 0 {
			m.collectionViews[cvIdx].cursor = len(m.collectionViews[cvIdx].rows) - 1
			m.collectionViews[cvIdx].autoScroll()
		}
		note := fmt.Sprintf("imported %d rows from %s", len(deduped), format)
		if skipped > 0 {
			note = fmt.Sprintf("imported %d rows from %s, skipped %d duplicates", len(deduped), format, skipped)
		}
		m = m.setCollectionCursorNote(cvIdx, note)
		// Stay in modeAddClip with an empty buffer so another paste is ready.
		m.resetAddClipInput(cvIdx, true)
		return m, nil
	}

	return m.addSingleCollectionRow(cvIdx, value)
}

// addRowOutcome describes the post-write behavior that a caller of
// addCollectionRow wants: whether to keep the add slot focused for more pastes,
// whether to flow into inline-edit mode when metadata is still incomplete,
// whether to kick off an async metadata probe, and what note to show inline.
type addRowOutcome struct {
	stayInAddMode     bool
	editOnEmptyFields bool
	probeURL          string
	note              string
}

// addCollectionRow is the single shared writer used by every add path
// (suggestion, raw link, async result). Callers build the row themselves (so
// they can pre-apply metadata from whatever source they have), then hand it
// off along with an outcome describing what mode to land in. This keeps the
// "append, scroll, persist, resolve" invariants in one place and lets the
// two add flows implicitly share each other's behavior (e.g. typed entries
// without metadata naturally flow into edit mode on the first empty field).
func (m Model) addCollectionRow(cvIdx int, newRow csvplan.CollectionRow, outcome addRowOutcome) (tea.Model, tea.Cmd) {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m, nil
	}
	v := m.collectionViews[cvIdx]
	newRow.Index = len(v.rows) + 1

	v.rows = append(v.rows, newRow)
	v.cursor = len(v.rows) - 1
	v.autoScroll()
	v.addFocus = outcome.stayInAddMode
	m.collectionViews[cvIdx] = v

	m = writeCollection(m, cvIdx)
	m = reResolve(m)
	m = maybeAutoRenderRow(m, cvIdx, newRow.Index)
	m.resetAddClipInput(cvIdx, outcome.stayInAddMode)
	if !outcome.stayInAddMode {
		m.mode = modeNormal
	}

	var cmd tea.Cmd
	if outcome.probeURL != "" {
		if cv := m.collectionViews[cvIdx]; cv.cursor >= 0 && cv.cursor < len(cv.rows) {
			m = m.setCollectionRowStatus(cvIdx, cv.rows[cv.cursor].Index, "probing")
		}
		cmd = probeMetadata(outcome.probeURL, cvIdx)
	}

	if outcome.editOnEmptyFields && cmd == nil {
		rowIdx := len(m.collectionViews[cvIdx].rows) - 1
		if fieldIdx, ok := firstEmptyImportantField(m.collectionViews[cvIdx], rowIdx); ok {
			m = m.enterInlineEditOn(cvIdx, rowIdx, fieldIdx)
		}
	}

	if strings.TrimSpace(outcome.note) != "" {
		m = m.setCollectionCursorNote(cvIdx, outcome.note)
	}
	return m, cmd
}

// firstEmptyImportantField returns the column index of the first empty
// title/artist field on the given row, or (0, false) if both are filled.
// Used by addCollectionRow to decide whether to flow into inline-edit.
func firstEmptyImportantField(v collectionView, rowIdx int) (int, bool) {
	if rowIdx < 0 || rowIdx >= len(v.rows) {
		return 0, false
	}
	row := v.rows[rowIdx]
	for i, col := range v.columns {
		switch col.field {
		case "title", "artist":
			if strings.TrimSpace(row.CustomFields[col.field]) == "" {
				return i, true
			}
		}
	}
	return 0, false
}

func (m Model) addSuggestedCollectionRow(cvIdx int, suggestion songSuggestion) (tea.Model, tea.Cmd) {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m, nil
	}
	coll := m.collections[m.collectionNames[cvIdx]]
	newRow := project.BuildCollectionRow(coll, suggestion.Link)
	applySuggestionToRow(coll, &newRow, suggestion)
	return m.addCollectionRow(cvIdx, newRow, addRowOutcome{
		stayInAddMode: false,
		note:          fmt.Sprintf("added from cache: %s - %s", suggestion.Title, suggestion.Artist),
	})
}

// enterInlineEditOn puts the model into modeInlineEdit on the given row + field.
func (m Model) enterInlineEditOn(cvIdx, rowIdx, fieldIdx int) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	v := m.collectionViews[cvIdx]
	if rowIdx < 0 || rowIdx >= len(v.rows) {
		return m
	}
	cols := v.columns
	if len(cols) == 0 {
		return m
	}
	if fieldIdx < 0 || fieldIdx >= len(cols) {
		fieldIdx = 0
	}
	v.cursor = rowIdx
	v.autoScroll()
	v.editing = true
	v.editFieldIdx = fieldIdx
	field := cols[fieldIdx].field
	v.editValue = v.rows[rowIdx].CustomFields[field]
	v.editCursor = len(v.editValue)
	m.editFieldIdx = fieldIdx
	m.editValue = v.editValue
	m.editOriginal = v.editValue
	m.editCursor = v.editCursor
	m.collectionViews[cvIdx] = v
	m.mode = modeInlineEdit
	return m.refreshInlineEditHint(cvIdx)
}

func (m Model) handleCollectionKeyWithMutations(cvIdx int, msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.collectionViews[cvIdx]
	key := msg.String()

	switch key {
	case "up", "k":
		if v.cursor > 0 {
			v.cursor--
			v.autoScroll()
		}
		m.collectionViews[cvIdx] = v
		return m, nil

	case "down", "j":
		if v.cursor < len(v.rows)-1 {
			v.cursor++
			v.autoScroll()
		}
		m.collectionViews[cvIdx] = v
		return m, nil

	case "J", "shift+down":
		if v.cursor < len(v.rows)-1 {
			v.rows[v.cursor], v.rows[v.cursor+1] = v.rows[v.cursor+1], v.rows[v.cursor]
			v.cursor++
			v.autoScroll()
			m.collectionViews[cvIdx] = v
			m = reindexAndWriteCollection(m, cvIdx)
			return m, nil
		}
		return m, nil

	case "K", "shift+up":
		if v.cursor > 0 {
			v.rows[v.cursor], v.rows[v.cursor-1] = v.rows[v.cursor-1], v.rows[v.cursor]
			v.cursor--
			v.autoScroll()
			m.collectionViews[cvIdx] = v
			m = reindexAndWriteCollection(m, cvIdx)
			return m, nil
		}
		return m, nil

	case "a":
		m.mode = modeAddClip
		m.addCvIdx = cvIdx
		m.resetAddClipInput(cvIdx, true)
		return m, nil

	case "d":
		return m.processDuplicateRow(cvIdx), nil

	case "x":
		if len(v.rows) == 0 {
			return m, nil
		}
		row := v.rows[v.cursor]
		title := sanitize(row.CustomFields["title"])
		if title == "" {
			title = sanitize(row.Link)
		}
		m.deleteDesc = fmt.Sprintf("row %d %q", row.Index, title)
		m.mode = modeConfirmDelete
		v.confirmDelete = fmt.Sprintf("Delete %s? [y/n]", m.deleteDesc)
		// The prompt consumes a line of the visible-row budget, which can
		// shrink the window enough to scroll the cursor row (and therefore
		// the prompt) out of view; re-anchor now that confirmDelete is set.
		v.autoScroll()
		m.collectionViews[cvIdx] = v
		return m, nil

	case "e":
		if len(v.rows) == 0 {
			return m, nil
		}
		m.mode = modeInlineEdit
		m.editFieldIdx = 0
		cols := v.columns
		if len(cols) > 0 {
			field := cols[0].field
			m.editValue = v.rows[v.cursor].CustomFields[field]
			m.editOriginal = m.editValue
			m.editCursor = len(m.editValue)
		}
		m.collectionViews[cvIdx].editing = true
		m.collectionViews[cvIdx].editFieldIdx = m.editFieldIdx
		m.collectionViews[cvIdx].editValue = m.editValue
		m.collectionViews[cvIdx].editCursor = m.editCursor
		m = m.refreshInlineEditHint(cvIdx)
		return m, nil

	case "E":
		collName := m.collectionNames[cvIdx]
		coll := m.collections[collName]
		if coll.Plan == "" {
			return m, nil
		}
		_ = openExternalPath(coll.Plan)
		m.statusMsg = fmt.Sprintf("Opened %s — press u to refresh", filepath.Base(coll.Plan))
		return m, nil

	case "m":
		if v.collCfg.Config.LibraryName() == config.LibraryFolder {
			return m, nil
		}
		c := execCommand("powerhour", "library", "match", "--project", m.pp.Root, "--collection", m.collectionNames[cvIdx])
		return m, tea.ExecProcess(c, func(err error) tea.Msg { return libraryMatchDoneMsg{err: err} })

	case "f":
		if len(v.rows) == 0 {
			return m, nil
		}
		row := v.rows[v.cursor]
		return m.startCollectionFetchJob(cvIdx, []csvplan.CollectionRow{row}, false), nil

	case "F":
		return m.startCollectionFetchJob(cvIdx, append([]csvplan.CollectionRow(nil), v.rows...), true), nil

	case "r":
		if len(v.rows) == 0 {
			return m, nil
		}
		row := v.rows[v.cursor]
		return m.startCollectionRenderJob(cvIdx, []csvplan.CollectionRow{row}, false), nil

	case "R":
		return m.startCollectionRenderJob(cvIdx, append([]csvplan.CollectionRow(nil), v.rows...), true), nil

	case "v":
		if !m.vlcAvailable() {
			m.statusMsg = "vlc not found — install VLC to preview clips"
			return m, nil
		}
		if len(v.rows) == 0 {
			return m, nil
		}
		vlcPath := m.vlcPath()
		collName := m.collectionNames[cvIdx]
		coll := m.collections[collName]
		row := v.rows[v.cursor]
		m = m.setCollectionRowNote(cvIdx, row.Index, "opening vlc...")
		segPath, _ := resolveRenderedSegmentPath(newSegmentScanner(), m.pp, m.cfg, m.positions(), collName, coll, row)
		if segPath != "" {
			if err := playFileInVLC(vlcPath, segPath); err != nil {
				m.statusMsg = fmt.Sprintf("vlc error: %v", err)
			}
		} else {
			srcPath := m.resolveVideoPath(row)
			if srcPath != "" {
				stopSeconds := row.Start.Seconds()
				if row.DurationSeconds > 0 {
					stopSeconds += float64(row.DurationSeconds)
				}
				if err := playClipInVLC(vlcPath, srcPath, row.Start.Seconds(), stopSeconds); err != nil {
					m.statusMsg = fmt.Sprintf("vlc error: %v", err)
				}
			} else {
				m.statusMsg = "No rendered or cached file found"
			}
		}
		return m, nil

	case "alt+v":
		if !m.vlcAvailable() {
			m.statusMsg = "vlc not found — install VLC to preview clips"
			return m, nil
		}
		if len(v.rows) == 0 {
			return m, nil
		}
		vlcPath := m.vlcPath()
		row := v.rows[v.cursor]
		m = m.setCollectionRowNote(cvIdx, row.Index, "opening vlc...")
		srcPath := m.resolveVideoPath(row)
		if srcPath == "" {
			m.statusMsg = "No rendered or cached file found"
			return m, nil
		}
		if err := playFileInVLC(vlcPath, srcPath); err != nil {
			m.statusMsg = fmt.Sprintf("vlc error: %v", err)
		}
		return m, nil

	case "V":
		if !m.vlcAvailable() {
			m.statusMsg = "vlc not found — install VLC to preview clips"
			return m, nil
		}
		if len(v.rows) == 0 {
			return m, nil
		}
		vlcPath := m.vlcPath()
		collName := m.collectionNames[cvIdx]
		coll := m.collections[collName]
		m.collectionViews[cvIdx].activity = "opening vlc..."
		allPaths := resolveCollectionAllPathsWithFallback(m.pp, m.cfg, m.positions(), collName, coll, m.cacheIdx)
		tmpDir := filepath.Join(m.pp.MetaDir, "tmp")
		_, _, err := playPlaylistInVLC(vlcPath, allPaths, tmpDir)
		if err != nil {
			m.statusMsg = fmt.Sprintf("vlc error: %v", err)
		}
		m.collectionViews[cvIdx].activity = ""
		return m, nil
	}

	m.collectionViews[cvIdx] = v
	return m, nil
}

func (m Model) handleTimelineKeyWithMutations(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.timelineView
	key := msg.String()

	// While a slot is marked, ↑/↓ walk only the slots it could actually trade
	// with. Every other slot is a dead stop under this gesture — a swap needs
	// a partner from the same pool — so stepping onto one is a keypress that
	// cannot lead anywhere.
	if v.marked && v.focusPanel == 1 && !v.concatFocus {
		switch key {
		case "up", "k":
			return m.moveMarkedCursor(v, -1), nil
		case "down", "j":
			return m.moveMarkedCursor(v, +1), nil
		}
	}

	switch key {
	case "r":
		c := execCommand("powerhour", "finalize", "--project", m.pp.Root)
		return m, tea.ExecProcess(c, func(err error) tea.Msg {
			return finalizeDoneMsg{err: err}
		})

	case "up", "k":
		if v.concatFocus {
			// Already at top.
		} else if v.focusPanel == 0 {
			if v.seqCursor > 0 {
				v.seqCursor--
			} else {
				v.concatFocus = true
			}
		} else {
			if v.resCursor > 0 {
				v.resCursor--
				v.autoScrollRes()
			} else if len(v.sequence) > 0 {
				v.focusPanel = 0
				v.seqCursor = len(v.sequence) - 1
			} else {
				v.focusPanel = 0
				v.concatFocus = true
			}
		}
		m.timelineView = v
		return m, nil

	case "down", "j":
		if v.concatFocus {
			v.concatFocus = false
			if len(v.sequence) > 0 {
				v.focusPanel = 0
				v.seqCursor = 0
			} else if len(v.resolved) > 0 {
				v.focusPanel = 1
				v.resCursor = 0
				v.autoScrollRes()
			}
		} else if v.focusPanel == 0 {
			if v.seqCursor < len(v.sequence)-1 {
				v.seqCursor++
			} else if len(v.resolved) > 0 {
				v.focusPanel = 1
				if v.resCursor >= len(v.resolved) {
					v.resCursor = len(v.resolved) - 1
				}
				if v.resCursor < 0 {
					v.resCursor = 0
				}
				v.autoScrollRes()
			}
		} else {
			if v.resCursor < len(v.resolved)-1 {
				v.resCursor++
				v.autoScrollRes()
			}
		}
		m.timelineView = v
		return m, nil

	case "x":
		if v.concatFocus {
			if !v.concatExists {
				return m, nil
			}
			m.deleteDesc = fmt.Sprintf("output %q", filepath.Base(v.concatPath))
			m.mode = modeConfirmDelete
			v.confirmDelete = fmt.Sprintf("Delete %s? [y/n]", m.deleteDesc)
			m.timelineView = v
			return m, nil
		}
		return m, nil

	case "s":
		return m.handleOrderSelect(v)

	case "enter":
		if v.marked {
			return m.handleOrderSelect(v)
		}
		return m, nil

	case "l":
		return m.handleOrderToggleLock(v)

	case "S":
		return m.handleOrderShuffle(v)

	case "e", "E":
		if v.concatFocus {
			if !v.concatExists {
				m.statusMsg = "Not yet exported — press r to finalize"
				return m, nil
			}
			if err := openExternalPath(v.concatPath); err != nil {
				m.statusMsg = fmt.Sprintf("Open error: %v", err)
				return m, nil
			}
			m.statusMsg = fmt.Sprintf("Opened %s", filepath.Base(v.concatPath))
			return m, nil
		}
		if err := openExternalPath(m.pp.ConfigFile); err != nil {
			m.statusMsg = fmt.Sprintf("Open error: %v", err)
			return m, nil
		}
		m.statusMsg = fmt.Sprintf("Opened %s — edit timeline.sequence, then press u to refresh", filepath.Base(m.pp.ConfigFile))
		return m, nil

	case "v":
		if !m.vlcAvailable() {
			m.statusMsg = "vlc not found — install VLC to preview clips"
			return m, nil
		}
		vlcPath := m.vlcPath()
		// Concat row: play the concat output.
		if v.concatFocus {
			if v.concatExists {
				if err := playFileInVLC(vlcPath, v.concatPath); err != nil {
					m.statusMsg = fmt.Sprintf("vlc error: %v", err)
				}
			} else {
				m.statusMsg = "Not yet exported — press r to finalize"
			}
			return m, nil
		}
		if v.focusPanel == 0 && len(v.sequence) > 0 {
			paths := resolveSequenceEntrySegmentPathsWithFallback(m.pp, m.cfg, m.positions(), m.collections, m.cacheIdx, v.seqCursor)
			if len(paths) == 0 {
				m.statusMsg = "No segments for this entry"
				return m, nil
			}
			if len(paths) == 1 {
				if paths[0] != "" {
					if err := playFileInVLC(vlcPath, paths[0]); err != nil {
						m.statusMsg = fmt.Sprintf("vlc error: %v", err)
					}
				} else {
					m.statusMsg = "No rendered or cached file found"
				}
			} else {
				tmpDir := filepath.Join(m.pp.MetaDir, "tmp")
				_, _, err := playPlaylistInVLC(vlcPath, paths, tmpDir)
				if err != nil {
					m.statusMsg = fmt.Sprintf("vlc error: %v", err)
				}
			}
		} else if v.focusPanel == 1 && len(v.resolved) > 0 && v.resCursor >= 0 && v.resCursor < len(v.resolved) {
			paths := resolveAllTimelineSegmentPathsWithFallback(m.pp, m.cfg, m.collections, m.cacheIdx)
			if v.resCursor >= len(paths) || paths[v.resCursor] == "" {
				m.statusMsg = "No rendered or cached file found"
				return m, nil
			}
			if err := playFileInVLC(vlcPath, paths[v.resCursor]); err != nil {
				m.statusMsg = fmt.Sprintf("vlc error: %v", err)
			}
		}
		return m, nil

	case "V":
		if !m.vlcAvailable() {
			m.statusMsg = "vlc not found — install VLC to preview clips"
			return m, nil
		}
		vlcPath := m.vlcPath()
		// Concat row: V plays just the concat file (same as v).
		if v.concatFocus {
			if v.concatExists {
				if err := playFileInVLC(vlcPath, v.concatPath); err != nil {
					m.statusMsg = fmt.Sprintf("vlc error: %v", err)
				}
			} else {
				m.statusMsg = "Not yet exported — press r to finalize"
			}
			return m, nil
		}
		allPaths := resolveAllTimelineSegmentPathsWithFallback(m.pp, m.cfg, m.collections, m.cacheIdx)
		if len(allPaths) == 0 {
			m.statusMsg = "No timeline segments found"
			return m, nil
		}
		tmpDir := filepath.Join(m.pp.MetaDir, "tmp")
		_, _, err := playPlaylistInVLC(vlcPath, allPaths, tmpDir)
		if err != nil {
			m.statusMsg = fmt.Sprintf("vlc error: %v", err)
		}
		return m, nil
	}

	m.timelineView = v
	return m, nil
}

// currentOrderSlot returns the cursor's playback-order slot, or ok=false
// when the cursor isn't on a mutable playback-order row (wrong panel, the
// concat row, or out of range).
func currentOrderSlot(m Model, v timelineView) (int, playback.Slot, bool) {
	if v.focusPanel != 1 || v.concatFocus {
		return 0, playback.Slot{}, false
	}
	slot := v.resCursor
	if slot < 0 || slot >= len(m.order.Slots) {
		return 0, playback.Slot{}, false
	}
	return slot, m.order.Slots[slot], true
}

// handleOrderSelect implements the `s` gesture. Which of the two modes it
// arms comes from the collection's `selection`, never from its name (ADR
// 0002), because the two selections make different questions answerable:
//
//   - repeat: the pool cycles, so "what plays here?" has a list of answers
//     and no other slot is implicated. ←/→ walk that list in place.
//   - once: every row holds exactly one slot, so changing one slot always
//     means trading with another. Mark this slot, move the cursor to the
//     slot you want to trade with, press s or Enter.
func (m Model) handleOrderSelect(v timelineView) (tea.Model, tea.Cmd) {
	slot, sl, ok := currentOrderSlot(m, v)
	if !ok {
		return m, nil
	}
	if sl.File != "" {
		v.orderNote = "file entries have no pool"
		m.timelineView = v
		return m, nil
	}
	coll, ok := m.collections[sl.Collection]
	if !ok {
		v.orderNote = fmt.Sprintf("collection %q is not configured", sl.Collection)
		m.timelineView = v
		return m, nil
	}

	if len(playback.Pool(coll)) == 0 {
		v.orderNote = fmt.Sprintf("collection %q has no rows to choose from", sl.Collection)
		m.timelineView = v
		return m, nil
	}

	if coll.Config.SelectionValue() != config.SelectionRepeat {
		return m.markOrSwap(v, slot, sl)
	}

	// Snapshot before the first step so Esc has something exact to restore.
	// The pending edit lives only in m.order until Enter, which is what makes
	// the preview honest: nothing on disk has changed yet.
	v.cycling = true
	v.cycleSlot = slot
	v.cycleBackup = append([]playback.Slot(nil), m.order.Slots...)
	v.cycleOffset = 0
	v.orderNote = cycleNote
	m.timelineView = v
	return m, nil
}

// moveMarkedCursor steps the cursor to the next slot in the marked slot's
// collection, in the given direction, and stops at the ends rather than
// wrapping. A collection with a single slot leaves the cursor where it is.
func (m Model) moveMarkedCursor(v timelineView, delta int) Model {
	if v.markedSlot < 0 || v.markedSlot >= len(m.order.Slots) {
		return m
	}
	want := m.order.Slots[v.markedSlot].Collection
	for i := v.resCursor + delta; i >= 0 && i < len(m.order.Slots); i += delta {
		if m.order.Slots[i].Collection == want {
			v.resCursor = i
			v.autoScrollRes()
			break
		}
	}
	m.timelineView = v
	return m
}

// markNote is the footer line the mark-and-swap mode holds while a slot is
// marked and waiting for its partner.
const markNote = "↑/↓ to the slot to trade with · s or Enter to swap · Esc to cancel"

// markOrSwap is the `once` half of the `s` gesture. Unlike cycle mode it is
// not modal — the whole point is to move the cursor while a slot is marked —
// so it claims no keys beyond s, Enter and Esc. The swap itself commits
// immediately, because there is no intermediate state to preview: the second
// press names the partner and the trade is complete.
func (m Model) markOrSwap(v timelineView, slot int, sl playback.Slot) (tea.Model, tea.Cmd) {
	if !v.marked {
		v.marked = true
		v.markedSlot = slot
		v.orderNote = markNote
		m.timelineView = v
		return m, nil
	}
	if v.markedSlot == slot {
		v.marked = false
		v.orderNote = ""
		m.timelineView = v
		return m, nil
	}
	if m.order.Slots[v.markedSlot].Collection != sl.Collection {
		v.marked = false
		v.orderNote = "can only swap slots within the same collection"
		m.timelineView = v
		return m, nil
	}
	if err := playback.Swap(&m.order, v.markedSlot, slot); err != nil {
		v.marked = false
		v.orderNote = err.Error()
		m.timelineView = v
		return m, nil
	}
	v.marked = false
	m.timelineView = v
	return m.persistOrder("swapped"), nil
}

// handleOrderCycle steps the cycling slot's occupant by delta. The step is
// pending: it lands in m.order and the panel re-renders from it, but nothing
// is written until commitOrderCycle. The step itself is playback.Cycle — this
// holds no logic beyond finding the collection and its pool (ADR 0003).
func (m Model) handleOrderCycle(v timelineView, delta int) (tea.Model, tea.Cmd) {
	slot := v.cycleSlot
	if !v.cycling || slot < 0 || slot >= len(m.order.Slots) {
		v.cycling = false
		m.timelineView = v
		return m, nil
	}
	sl := m.order.Slots[slot]
	coll, ok := m.collections[sl.Collection]
	if !ok {
		v.cycling = false
		v.orderNote = fmt.Sprintf("collection %q is not configured", sl.Collection)
		m.timelineView = v
		return m, nil
	}
	// Every step re-applies one accumulated offset to a pristine copy of the
	// snapshot, so exactly two slots ever differ from where they started. The
	// alternative — stepping the already-stepped order — composes swaps, and
	// each partner the walk passed through keeps the row the previous step
	// handed it instead of the one it began with.
	next := v.cycleOffset + delta
	restored := append([]playback.Slot(nil), v.cycleBackup...)
	probe := m.order
	probe.Slots = restored
	if err := playback.Cycle(&probe, slot, coll.Config.SelectionValue(), playback.Pool(coll), next); err != nil {
		v.orderNote = err.Error()
		m.timelineView = v
		return m, nil
	}
	m.order = probe
	v.cycleOffset = next
	v.orderNote = cycleNote
	m.timelineView = v
	return previewOrder(m), nil
}

// cycleNote is the footer line cycle mode holds while a pending edit is up.
const cycleNote = "←/→ change · Enter to commit · Esc to undo"

// previewOrder re-derives the timeline from the in-memory order WITHOUT
// touching playback-order.yaml, so a pending cycle edit is visible in the
// panel while remaining uncommitted. persistOrder is the committing sibling.
func previewOrder(m Model) Model {
	placements, err := playback.Placements(m.order, m.cfg, m.collections)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Playback order error: %v", err)
		return m
	}
	m.timeline = project.EntriesFromPlacements(placements)
	m.timelineView.resolved = m.timeline
	m.timelineView.order = m.order
	m.cacheStatus = buildCacheStatus(m.cfg, m.collections, m.positions(), m.cacheIdx, m.pp, m.srcCache)
	return m
}

// commitOrderCycle writes the pending edit to playback-order.yaml and leaves
// cycle mode. This is the only place a cycle reaches disk.
func (m Model) commitOrderCycle() Model {
	v := m.timelineView
	changed := 0
	for i, sl := range m.order.Slots {
		if i < len(v.cycleBackup) && v.cycleBackup[i].RowID != sl.RowID {
			changed++
		}
	}
	v.cycling = false
	v.cycleBackup = nil
	v.cycleOffset = 0
	m.timelineView = v
	if changed == 0 {
		m.timelineView.orderNote = ""
		return m
	}
	return m.persistOrder(fmt.Sprintf("committed %d slots", changed))
}

// cancelOrderCycle restores the order captured when cycle mode was armed and
// leaves. Nothing was written, so there is nothing to roll back on disk.
func (m Model) cancelOrderCycle() Model {
	v := m.timelineView
	if v.cycleBackup != nil {
		m.order.Slots = v.cycleBackup
	}
	v.cycling = false
	v.cycleBackup = nil
	v.cycleOffset = 0
	v.orderNote = ""
	m.timelineView = v
	return previewOrder(m)
}

// handleOrderToggleLock implements the `l` gesture.
func (m Model) handleOrderToggleLock(v timelineView) (tea.Model, tea.Cmd) {
	slot, sl, ok := currentOrderSlot(m, v)
	if !ok {
		return m, nil
	}
	if sl.File != "" {
		v.orderNote = "file entries have no pool"
		m.timelineView = v
		return m, nil
	}
	locked := !sl.Locked
	if err := playback.SetLock(&m.order, slot, locked); err != nil {
		v.orderNote = err.Error()
		m.timelineView = v
		return m, nil
	}
	note := "locked"
	if !locked {
		note = "unlocked"
	}
	m.timelineView = v
	return m.persistOrderLockOnly(note), nil
}

// handleOrderShuffle implements the `S` gesture: shuffle the unlocked slots
// of the cursor slot's collection. Scope is global across the whole order,
// not the sequence entry — see playback.Shuffle's doc comment.
func (m Model) handleOrderShuffle(v timelineView) (tea.Model, tea.Cmd) {
	_, sl, ok := currentOrderSlot(m, v)
	if !ok {
		return m, nil
	}
	if sl.File != "" {
		v.orderNote = "file entries have no pool"
		m.timelineView = v
		return m, nil
	}
	coll, ok := m.collections[sl.Collection]
	if !ok {
		v.orderNote = fmt.Sprintf("collection %q is not configured", sl.Collection)
		m.timelineView = v
		return m, nil
	}

	touched := 0
	for _, s := range m.order.Slots {
		if s.Collection == sl.Collection && !s.Locked {
			touched++
		}
	}

	if err := playback.Shuffle(&m.order, sl.Collection, coll.Config.SelectionValue(), playback.Pool(coll), nil); err != nil {
		v.orderNote = err.Error()
		m.timelineView = v
		return m, nil
	}
	m.timelineView = v
	return m.persistOrder(fmt.Sprintf("shuffled %d slots", touched)), nil
}

// persistOrder writes the mutated order via playback.Save, then re-resolves
// through the same syncPlaybackOrder helper NewModel/reResolve use — so the
// panel and `finalize` never disagree — and recomputes the readiness dots,
// since a mutation can go stale relative to already-rendered segments.
func (m Model) persistOrder(note string) Model {
	return m.persistOrderWithReadiness(note, true)
}

// persistOrderLockOnly is persistOrder for a mutation that moved no row.
// Locking changes which slots Shuffle may touch and nothing else — no row
// changes position, so no segment's expected filename changes and no dot can
// change colour. Rebuilding readiness anyway walks every collection and
// re-resolves every row's source, which is what made a lock cost a round of
// network stats on a plan whose links sit on a mounted share.
func (m Model) persistOrderLockOnly(note string) Model {
	return m.persistOrderWithReadiness(note, false)
}

func (m Model) persistOrderWithReadiness(note string, readiness bool) Model {
	if err := playback.Save(m.pp.Root, m.order); err != nil {
		m.statusMsg = fmt.Sprintf("Save playback order error: %v", err)
		return m
	}
	m = syncPlaybackOrder(m)
	if readiness {
		m.cacheStatus = buildCacheStatus(m.cfg, m.collections, m.positions(), m.cacheIdx, m.pp, m.srcCache)
	}
	m.timelineView.orderNote = note
	return m
}

// syncPlaybackOrder resolves the playback order through playback.ResolveOrder
// / playback.Placements — the same function `finalize` calls (ADR 0003) — and
// refreshes every field derived from it: the timeline, the panel's resolved
// preview, its order (for lock glyphs and mutation), and the reconcile
// summary. Never resolves or reconciles independently.
func syncPlaybackOrder(m Model) Model {
	if len(m.cfg.Timeline.Sequence) == 0 {
		return m
	}
	// The reconcile changes are deliberately discarded: the panel shows the
	// resolved order, and a resolve that never saves would re-report the same
	// drift on every launch forever. `powerhour order` is where reconcile
	// changes are reported, and it persists them.
	order, _, err := playback.ResolveOrder(m.pp.Root, m.cfg, m.collections)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Playback order error: %v", err)
		return m
	}
	placements, err := playback.Placements(order, m.cfg, m.collections)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Playback order error: %v", err)
		return m
	}
	timeline := project.EntriesFromPlacements(placements)
	m.order = order
	m.timeline = timeline
	m.timelineView.resolved = timeline
	m.timelineView.order = order
	return m
}

func (m Model) handleCacheKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.cacheView
	entries := v.entries()
	key := msg.String()

	switch key {
	case "up", "k":
		if v.cursor > 0 {
			v.cursor--
			v.autoScroll()
		}
	case "down", "j":
		if v.cursor < len(entries)-1 {
			v.cursor++
			v.autoScroll()
		}
	case "f":
		v.toggle()
	case "a":
		m.mode = modeAddCache
		v.addFocus = true
		v.addBuffer = ""
		v.addCursor = 0
		v.addHint = ""
		m.cacheView = v
		return m, nil
	case "e":
		if len(entries) == 0 || v.cursor >= len(entries) || len(v.columns) == 0 {
			m.cacheView = v
			return m, nil
		}
		entry := entries[v.cursor]
		if strings.TrimSpace(entry.Identifier) == "" {
			m.statusMsg = "No cache identifier for selected entry"
			m.cacheView = v
			return m, nil
		}
		v.editing = true
		v.editFieldIdx = 0
		v.editValue = entry.Values[0]
		v.editCursor = len(v.editValue)
		v.editHint = ""
		m.mode = modeCacheInlineEdit
		m.cacheView = v
		return m, nil
	case "D":
		if len(entries) == 0 {
			m.cacheView = v
			return m, nil
		}
		m.cacheView = v
		return m.openDoctorOverlay(append([]cacheEntry(nil), entries...), false), nil
	case "d":
		if len(entries) == 0 {
			m.cacheView = v
			return m, nil
		}
		m.cacheView = v
		return m.openDoctorOverlay(append([]cacheEntry(nil), entries...), true), nil
	case "x":
		if len(entries) == 0 || v.cursor >= len(entries) {
			m.cacheView = v
			return m, nil
		}
		entry := entries[v.cursor]
		title := entry.Label()
		m.deleteDesc = fmt.Sprintf("cache entry %q", title)
		m.mode = modeConfirmDelete
		v.confirmDelete = fmt.Sprintf("Delete %s? [y/n]", m.deleteDesc)
		m.cacheView = v
		return m, nil
	case "v":
		if !m.vlcAvailable() {
			m.statusMsg = "vlc not found — install VLC to preview clips"
			m.cacheView = v
			return m, nil
		}
		if len(entries) == 0 || v.cursor >= len(entries) {
			m.cacheView = v
			return m, nil
		}
		vlcPath := m.vlcPath()
		entry := entries[v.cursor]
		m = m.setCacheRowNote(entry.Identifier, "opening vlc...")
		if entry.CachedPath != "" {
			if err := playFileInVLC(vlcPath, entry.CachedPath); err != nil {
				m.statusMsg = fmt.Sprintf("vlc error: %v", err)
			}
		} else {
			m.statusMsg = "No cached file"
		}
	case "V":
		if !m.vlcAvailable() {
			m.statusMsg = "vlc not found — install VLC to preview clips"
			m.cacheView = v
			return m, nil
		}
		if len(entries) == 0 {
			m.cacheView = v
			return m, nil
		}
		var allPaths []string
		for _, e := range entries {
			if e.CachedPath != "" {
				allPaths = append(allPaths, e.CachedPath)
			}
		}
		vlcPath := m.vlcPath()
		m.cacheView.activity = "opening vlc..."
		tmpDir := filepath.Join(m.pp.MetaDir, "tmp")
		_, _, err := playPlaylistInVLC(vlcPath, allPaths, tmpDir)
		if err != nil {
			m.statusMsg = fmt.Sprintf("vlc error: %v", err)
		}
		m.cacheView.activity = ""
	}

	m.cacheView = v
	return m, nil
}

func (m Model) handleCacheInlineEditKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.cacheView
	entries := v.entries()
	if !v.editing || len(entries) == 0 || v.cursor < 0 || v.cursor >= len(entries) || len(v.columns) == 0 {
		m.mode = modeNormal
		v.editing = false
		m.cacheView = v
		return m, nil
	}

	switch msg.Type {
	case tea.KeyEscape:
		v.editing = false
		v.editValue = ""
		v.editCursor = 0
		v.editHint = ""
		m.cacheView = v
		m.mode = modeNormal
		return m, nil

	case tea.KeyEnter:
		return m.saveCacheEdit(v, true)

	case tea.KeyTab:
		tm, _ := m.saveCacheEdit(v, false)
		m = tm.(Model)
		v = m.cacheView
		v.editFieldIdx = (v.editFieldIdx + 1) % len(v.columns)
		newEntries := v.entries()
		if v.cursor < len(newEntries) {
			v.editValue = newEntries[v.cursor].Values[v.editFieldIdx]
		} else {
			v.editValue = ""
		}
		v.editCursor = len(v.editValue)
		v.editing = true
		m.cacheView = v
		m.mode = modeCacheInlineEdit
		return m, nil

	case tea.KeyBackspace:
		if v.editCursor > 0 {
			_, size := utf8.DecodeLastRuneInString(v.editValue[:v.editCursor])
			v.editValue = v.editValue[:v.editCursor-size] + v.editValue[v.editCursor:]
			v.editCursor -= size
		}
	case tea.KeyDelete:
		if v.editCursor < len(v.editValue) {
			_, size := utf8.DecodeRuneInString(v.editValue[v.editCursor:])
			v.editValue = v.editValue[:v.editCursor] + v.editValue[v.editCursor+size:]
		}
	case tea.KeyLeft:
		if v.editCursor > 0 {
			_, size := utf8.DecodeLastRuneInString(v.editValue[:v.editCursor])
			v.editCursor -= size
		}
	case tea.KeyRight:
		if v.editCursor < len(v.editValue) {
			_, size := utf8.DecodeRuneInString(v.editValue[v.editCursor:])
			v.editCursor += size
		}
	case tea.KeyHome:
		v.editCursor = 0
	case tea.KeyEnd:
		v.editCursor = len(v.editValue)
	case tea.KeyCtrlU:
		// Unix-style kill-to-start-of-line: drop everything before the cursor.
		v.editValue = v.editValue[v.editCursor:]
		v.editCursor = 0
	case tea.KeySpace:
		v.editValue = v.editValue[:v.editCursor] + " " + v.editValue[v.editCursor:]
		v.editCursor++
	case tea.KeyRunes:
		r := string(msg.Runes)
		v.editValue = v.editValue[:v.editCursor] + r + v.editValue[v.editCursor:]
		v.editCursor += len(r)
	}

	m.cacheView = v
	return m, nil
}

// saveCacheEdit writes v.editValue into v.columns[v.editFieldIdx] for the
// entry under the cursor and persists the index. When exitMode is true, the
// model also returns to modeNormal and clears the edit state.
func (m Model) saveCacheEdit(v cacheView, exitMode bool) (tea.Model, tea.Cmd) {
	if m.cacheIdx == nil {
		m.statusMsg = "Cache index not loaded"
		v.editing = false
		m.cacheView = v
		m.mode = modeNormal
		return m, nil
	}

	entries := v.entries()
	entry := entries[v.cursor]
	field := v.columns[v.editFieldIdx]

	stored, ok := m.cacheIdx.GetByIdentifier(entry.Identifier)
	if !ok {
		m.statusMsg = "Cache entry not found"
		v.editing = false
		m.cacheView = v
		m.mode = modeNormal
		return m, nil
	}
	if !setCacheEntryField(&stored, field, v.editValue) {
		m.statusMsg = fmt.Sprintf("field %q is not editable", field)
		v.editing = false
		m.cacheView = v
		m.mode = modeNormal
		return m, nil
	}
	m.cacheIdx.SetEntry(stored)
	if err := cache.Save(m.pp, m.cacheIdx); err != nil {
		m.statusMsg = fmt.Sprintf("Cache save error: %v", err)
		v.editing = false
		m.cacheView = v
		m.mode = modeNormal
		return m, nil
	}

	if exitMode {
		v.editing = false
		v.editValue = ""
		v.editCursor = 0
		m.cacheView = v
		m.mode = modeNormal
	} else {
		m.cacheView = v
	}
	m = reloadState(m)
	if exitMode {
		m = m.setCacheCursorNote(fmt.Sprintf("saved %s", field))
	}
	return m, nil
}

func (v *cacheView) autoScroll() {
	visible := v.visibleRowCount()
	if v.cursor < v.scrollTop {
		v.scrollTop = v.cursor
	} else if v.cursor >= v.scrollTop+visible {
		v.scrollTop = v.cursor - visible + 1
	}
}

// openDoctorOverlay opens the cache doctor overlay for the given entries.
// When showAll is false (the "D" binding), only entries where normalization
// proposes a change (NeedsAttention) are included. When showAll is true (the
// "d" binding), every entry with a resolvable cache identifier is included,
// whether or not normalization proposes a change.
func (m Model) openDoctorOverlay(entries []cacheEntry, showAll bool) Model {
	idx, err := cache.Load(m.pp)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Cache load error: %v", err)
		return m
	}
	normCfg := cache.LoadNormalizationConfig()
	knownArtists := cachedoctor.BuildKnownArtists(idx, normCfg)

	var items []doctorItem
	for _, viewEntry := range entries {
		identifier := strings.TrimSpace(viewEntry.Identifier)
		if identifier == "" {
			continue
		}
		entry, ok := idx.GetByIdentifier(identifier)
		if !ok {
			continue
		}
		if showAll {
			finding, _, err := cachedoctor.InspectEntryAll(context.Background(), nil, normCfg, knownArtists, entry, false)
			if err != nil {
				continue
			}
			items = append(items, doctorItem{entry: entry, finding: finding})
			continue
		}
		finding, needsFix, err := cachedoctor.InspectEntry(context.Background(), nil, normCfg, knownArtists, entry, false)
		if err != nil {
			continue
		}
		if !needsFix {
			continue
		}
		items = append(items, doctorItem{entry: entry, finding: finding})
	}
	if len(items) == 0 {
		if showAll {
			m.statusMsg = "Cache is empty"
		} else {
			m.statusMsg = "All entries look clean"
		}
		return m
	}
	m.doctorInstanceSeq++
	overlay := newCacheDoctorOverlay(items, m.cacheView.columns, knownArtists, m.termWidth, m.termHeight, m.doctorInstanceSeq)
	m.doctorOverlay = &overlay
	m.overlay = overlayDoctor
	return m
}

type doctorRequeryDoneMsg struct {
	identifier string
	info       cache.RemoteIDInfo
	err        error
	instance   int
}

func (m Model) startDoctorRequery() (tea.Model, tea.Cmd) {
	if m.doctorOverlay == nil || m.doctorOverlay.requerying {
		return m, nil
	}
	if m.doctorOverlay.cursor < 0 || m.doctorOverlay.cursor >= len(m.doctorOverlay.findings) {
		return m, nil
	}
	item := m.doctorOverlay.findings[m.doctorOverlay.cursor]
	source := item.entry.Source
	if source == "" && len(item.entry.Links) > 0 {
		source = item.entry.Links[0]
	}
	if source == "" || !strings.Contains(source, "://") {
		m.statusMsg = "No URL to requery"
		return m, nil
	}
	identifier := item.finding.Identifier
	if strings.TrimSpace(identifier) == "" {
		m.statusMsg = "Cannot requery: entry has no stable identifier"
		return m, nil
	}
	m.doctorOverlay.requerying = true
	m.doctorOverlay.requeryID = identifier
	instance := m.doctorOverlay.instance
	pp := m.pp
	return m, func() tea.Msg {
		ctx := context.Background()
		logger := log.New(io.Discard, "", 0)
		svc, err := cache.NewService(ctx, pp, logger, nil)
		if err != nil {
			return doctorRequeryDoneMsg{identifier: identifier, err: err, instance: instance}
		}
		info, err := svc.QueryRemoteID(ctx, source)
		return doctorRequeryDoneMsg{identifier: identifier, info: info, err: err, instance: instance}
	}
}

func (m Model) applyCurrentDoctorEntry() Model {
	if m.doctorOverlay == nil {
		return m
	}
	o := m.doctorOverlay
	if o.cursor < 0 || o.cursor >= len(o.findings) {
		return m
	}
	item := o.findings[o.cursor]
	identifier := item.finding.Identifier

	idx, err := cache.Load(m.pp)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Cache load error: %v", err)
		return m
	}
	entry, ok := idx.GetByIdentifier(identifier)
	if !ok {
		m.statusMsg = "Entry not found in cache"
		return m
	}

	for i, field := range o.columns {
		if i >= len(o.editValues) {
			continue
		}
		setCacheEntryField(&entry, field, o.editValues[i])
	}

	idx.SetEntry(entry)

	var title, artist string
	if o.titleIdx >= 0 && o.titleIdx < len(o.editValues) {
		title = strings.TrimSpace(o.editValues[o.titleIdx])
	}
	artistTouched := false
	if o.artistIdx >= 0 && o.artistIdx < len(o.editValues) {
		artist = strings.TrimSpace(o.editValues[o.artistIdx])
		artistTouched = o.artistIdx < len(o.editTouched) && o.editTouched[o.artistIdx]
	}

	// If the user actively corrected the artist field, persist it as an
	// alias for future normalization and reapply it across the index, same
	// as the CLI's interactive "a" (alias+apply) path.
	aliasSaved := false
	if artistTouched && artist != "" && strings.TrimSpace(item.finding.AliasCandidate) != "" {
		if err := cache.SaveArtistAlias(item.finding.AliasCandidate, artist); err != nil {
			m.statusMsg = fmt.Sprintf("Alias save error: %v", err)
		} else {
			aliasSaved = true
			normCfg := cache.LoadNormalizationConfig()
			cachedoctor.ApplyAliasAcrossIndex(idx, normCfg, item.finding.AliasCandidate)
		}
	}

	if err := cache.Save(m.pp, idx); err != nil {
		m.statusMsg = fmt.Sprintf("Save error: %v", err)
		return m
	}
	o.applied++
	if artist != "" {
		o.rememberArtist(artist)
	}
	switch {
	case aliasSaved:
		m.statusMsg = fmt.Sprintf("Saved: %s – %s (alias remembered)", title, artist)
	case title != "" || artist != "":
		m.statusMsg = fmt.Sprintf("Saved: %s – %s", title, artist)
	default:
		m.statusMsg = "Saved"
	}
	m = reloadState(m)

	// Advance to next entry.
	if o.cursor < len(o.findings)-1 {
		o.cursor++
		o.loadCurrentEntry()
	}
	return m
}

func (v *collectionView) autoScroll() {
	visible := scrollAutoScrollBudget(v.visibleRowCount())
	if v.cursor < v.scrollTop {
		v.scrollTop = v.cursor
	} else if v.cursor >= v.scrollTop+visible {
		v.scrollTop = v.cursor - visible + 1
	}
}

// scrollAutoScrollBudget reserves the worst-case 2 lines a scrollable panel's
// "↑ N more above" / "↓ N more below" indicators can consume, so autoscroll
// never assumes more rows are visible than the renderer actually draws for a
// given scrollTop (the renderer reserves 1 line per indicator, dynamically,
// as it lays out the panel). Without this reservation the two disagree and
// the down indicator gets permanently stuck a line or two short of the true
// end, because autoscroll stops advancing scrollTop before the renderer's
// window has actually reached the last row.
func scrollAutoScrollBudget(panelHeight int) int {
	return max(panelHeight-2, 1)
}

// View satisfies tea.Model.
func (m Model) View() string {
	if m.termHeight == 0 || m.termWidth == 0 {
		return "Loading..."
	}

	var b strings.Builder

	// Header.
	b.WriteString(renderHeader(m))
	b.WriteByte('\n')
	b.WriteByte('\n')

	// Content — doctor/picker overlays replace the content area when active.
	var content string
	if m.overlay == overlayDoctor && m.doctorOverlay != nil {
		content = m.doctorOverlay.view()
	} else {
		switch m.viewKind(m.activeView) {
		case "timeline":
			content = m.timelineView.view(m.cacheStatus)
		case "collection":
			content = m.collectionViews[m.collectionViewIndex()].view()
		case "cache":
			content = m.cacheView.view()
		case "tools":
			content = m.toolsView.view()
		}
	}

	// Pad content to fill the available space so the status/footer stay fixed
	// at the bottom regardless of which view is active.
	// Chrome: header(1) + blank(1) + [content] + blank(1) + status(1) + footer(1) = 5 lines.
	targetLines := m.termHeight - dashboardChromeLines
	contentLines := strings.Count(content, "\n")
	b.WriteString(content)
	for contentLines < targetLines {
		b.WriteByte('\n')
		contentLines++
	}

	// Status line (always present — shows action feedback or stays empty).
	if m.statusMsg != "" {
		if m.job.active {
			b.WriteString(countYellow.Render(busySpinner(m.tick) + " " + m.statusMsg))
		} else {
			b.WriteString(countYellow.Render(m.statusMsg))
		}
	}
	b.WriteByte('\n')

	// Footer / input / confirm.
	if m.overlay == overlayDoctor && m.doctorOverlay != nil {
		b.WriteString(m.doctorOverlay.doctorFooter())
	} else {
		switch m.mode {
		case modeInput:
			b.WriteString(m.input.view())
		case modeConfirmDelete:
			// Collection view renders the prompt inline beneath the target
			// row (see collectionView.view), so its footer stays empty here.
			// Cache and timeline views still render the prompt via their own
			// renderHelpRow, which already handles this case.
			b.WriteString("")
		case modeInlineEdit:
			b.WriteString("")
		case modeAddClip:
			b.WriteString("")
		case modeAddCache:
			b.WriteString("")
		default:
			b.WriteString(renderFooter(m))
		}
	}

	result := b.String()

	// Full-screen overlays render on top.
	if m.overlay == overlayHelp {
		return renderHelpOverlay(m.viewKind(m.activeView), m.termWidth, m.termHeight)
	}

	return result
}

// --- Mutation processing ---

type editorDoneMsg struct {
	err           error
	collectionIdx int
}

type renderDoneMsg struct {
	err    error
	status string
}
type finalizeDoneMsg struct{ err error }

type libraryMatchDoneMsg struct{ err error }
type fetchDoneMsg struct {
	err    error
	status string
}

// metadataProbeMsg carries yt-dlp metadata for a newly added row.
type metadataProbeMsg struct {
	collectionIdx int
	link          string // URL used to match the target row (stable across add/delete)
	title         string
	artist        string
	err           error
}

func execCommand(name string, args ...string) *exec.Cmd {
	return exec.Command(name, args...)
}

var openExternalPath = func(path string) error {
	name, args := revealCommand(path)
	return execCommand(name, args...).Start()
}

// revealCommandForGOOS returns the platform-specific command and args to open a path.
// Split out so tests can exercise every GOOS branch.
func revealCommandForGOOS(goos, path string) (string, []string) {
	switch goos {
	case "darwin":
		return "open", []string{path}
	case "windows":
		return "explorer", []string{path}
	default:
		return "xdg-open", []string{path}
	}
}

func revealCommand(path string) (string, []string) {
	return revealCommandForGOOS(runtime.GOOS, path)
}

func (m Model) drainJobEvents() Model {
	if !m.job.active || m.job.events == nil {
		return m
	}
	for {
		select {
		case raw, ok := <-m.job.events:
			if !ok {
				m.job = dashboardJobState{}
				return m
			}
			switch evt := raw.(type) {
			case jobRowStatusEvent:
				if evt.collectionIdx >= 0 && evt.collectionIdx < len(m.collectionViews) {
					if m.collectionViews[evt.collectionIdx].rowStatus == nil {
						m.collectionViews[evt.collectionIdx].rowStatus = make(map[int]string)
					}
					if strings.TrimSpace(evt.status) == "" {
						delete(m.collectionViews[evt.collectionIdx].rowStatus, evt.rowIndex)
					} else {
						m.collectionViews[evt.collectionIdx].rowStatus[evt.rowIndex] = evt.status
					}
					if evt.status == "rendered" || evt.status == "cached" {
						m = markRowRenderedLive(m, evt.collectionIdx, evt.rowIndex)
					}
				}
			case jobCollectionStatusEvent:
				if evt.collectionIdx >= 0 && evt.collectionIdx < len(m.collectionViews) {
					m.collectionViews[evt.collectionIdx].activity = evt.status
				}
			case jobCacheRowStatusEvent:
				if m.cacheView.rowStatus == nil {
					m.cacheView.rowStatus = make(map[string]string)
				}
				if strings.TrimSpace(evt.status) == "" {
					delete(m.cacheView.rowStatus, evt.identifier)
				} else {
					m.cacheView.rowStatus[evt.identifier] = evt.status
				}
			case jobCacheStatusEvent:
				m.cacheView.activity = evt.status
			case jobCompletedEvent:
				if evt.err != nil {
					m.statusMsg = fmt.Sprintf("%s failed: %v", evt.label, evt.err)
				} else {
					m.statusMsg = evt.label
				}
				for i := range m.collectionViews {
					m.collectionViews[i].activity = ""
					if m.collectionViews[i].rowStatusUntil == nil {
						m.collectionViews[i].rowStatusUntil = make(map[int]int)
					}
					for rowIndex, status := range m.collectionViews[i].rowStatus {
						if strings.HasPrefix(strings.TrimSpace(status), "note:") {
							m.collectionViews[i].rowStatusUntil[rowIndex] = m.tick + errorNoteTicks
							continue
						}
						delete(m.collectionViews[i].rowStatus, rowIndex)
					}
				}
				m.cacheView.activity = ""
				m.cacheView.rowStatus = make(map[string]string)
				m.job = dashboardJobState{}
				m = reloadState(m)
				m = drainPendingAutoRerenders(m)
				return m
			}
		default:
			return m
		}
	}
}

func (m Model) startCollectionFetchJob(cvIdx int, rows []csvplan.CollectionRow, all bool) Model {
	if m.job.active {
		return m
	}
	collName := m.collectionNames[cvIdx]
	label := "Fetch"
	if all {
		m.collectionViews[cvIdx].activity = "fetching all"
		label = fmt.Sprintf("Fetch %s", collName)
	} else if len(rows) > 0 {
		m.collectionViews[cvIdx].rowStatus[rows[0].Index] = "fetching"
		label = fmt.Sprintf("Fetch %s row %d", collName, rows[0].Index)
	}
	m.statusMsg = label + "..."
	events := make(chan dashboardJobEvent, max(16, len(rows)*4))
	m.job = dashboardJobState{active: true, label: label, events: events}
	go runDashboardFetchJob(m.pp, collName, cvIdx, rows, all, events)
	return m
}

// matchNote is the row note for a video its library may already hold.
func matchNote(m *library.MatchError) string {
	c := m.Candidates[0]
	return fmt.Sprintf("%s may already have this: %s – %s (%s, yours %s) — press m to decide",
		m.Library, c.Artist, c.Title, library.FormatLength(c.Duration), library.FormatLength(m.Duration))
}

func runDashboardFetchJob(pp paths.ProjectPaths, collName string, cvIdx int, rows []csvplan.CollectionRow, all bool, events chan<- dashboardJobEvent) {
	defer close(events)
	ctx := context.Background()
	logger := log.New(io.Discard, "", 0)
	svc, err := cache.NewService(ctx, pp, logger, nil)
	if err != nil {
		events <- jobCompletedEvent{label: "Fetch", err: err}
		return
	}
	idx, err := cache.Load(pp)
	if err != nil {
		events <- jobCompletedEvent{label: "Fetch", err: err}
		return
	}
	if all {
		events <- jobCollectionStatusEvent{collectionIdx: cvIdx, status: "fetching all"}
		for _, row := range rows {
			events <- jobRowStatusEvent{collectionIdx: cvIdx, rowIndex: row.Index, status: "queued"}
		}
	}
	for _, row := range rows {
		events <- jobRowStatusEvent{collectionIdx: cvIdx, rowIndex: row.Index, status: "fetching"}
		result, err := svc.Resolve(ctx, idx, row.ToRow(), cache.ResolveOptions{Collection: collName})
		if match, ok := library.AsMatchError(err); ok {
			events <- jobRowStatusEvent{collectionIdx: cvIdx, rowIndex: row.Index, status: "note:" + matchNote(match)}
			continue
		}
		if err != nil {
			events <- jobRowStatusEvent{collectionIdx: cvIdx, rowIndex: row.Index, status: "note:ERROR - " + strings.TrimSpace(err.Error())}
			events <- jobCompletedEvent{label: "Fetch", err: err}
			return
		}
		if result.Updated {
			saveErr := cache.Save(pp, idx)
			if errors.Is(saveErr, cache.ErrLocalCopyKept) {
				result.Warning = saveErr.Error()
			} else if saveErr != nil {
				events <- jobRowStatusEvent{collectionIdx: cvIdx, rowIndex: row.Index, status: "note:ERROR - " + strings.TrimSpace(saveErr.Error())}
				events <- jobCompletedEvent{label: "Fetch", err: saveErr}
				return
			}
		}
		finalStatus := "OK"
		switch result.Status {
		case cache.ResolveStatusCached, cache.ResolveStatusMatched:
			finalStatus = "cached"
		case cache.ResolveStatusMissing:
			finalStatus = "note:ERROR - source could not be resolved"
		}
		if result.Pending != nil {
			finalStatus = "note:" + matchNote(result.Pending)
		} else if result.Warning != "" {
			finalStatus = "note:WARNING - " + result.Warning
		}
		events <- jobRowStatusEvent{collectionIdx: cvIdx, rowIndex: row.Index, status: finalStatus}
	}
	events <- jobCompletedEvent{label: "Fetch", err: nil}
}

func (m Model) startCollectionRenderJob(cvIdx int, rows []csvplan.CollectionRow, all bool) Model {
	if m.job.active {
		return m
	}
	collName := m.collectionNames[cvIdx]
	label := "Render"
	if all {
		m.collectionViews[cvIdx].activity = "rendering all"
		label = fmt.Sprintf("Render %s", collName)
	} else if len(rows) > 0 {
		m.collectionViews[cvIdx].rowStatus[rows[0].Index] = "queued"
		label = fmt.Sprintf("Render %s row %d", collName, rows[0].Index)
	}
	m.statusMsg = label + "..."
	events := make(chan dashboardJobEvent, max(32, len(rows)*8))
	m.job = dashboardJobState{active: true, label: label, events: events}
	go runDashboardRenderJob(m.pp, m.cfg, m.order, m.collectionNames[cvIdx], m.collections[m.collectionNames[cvIdx]], cvIdx, rows, all, events)
	return m
}

// renderPruneScope says what a dashboard render pass may prune from the
// project-wide render state: the whole collection when every row was
// rendered, and nothing at all when only the cursor row was.
func renderPruneScope(collName string, all bool) state.PruneScope {
	if !all {
		return state.PruneScope{}
	}
	return state.PruneCollections(collName)
}

func runDashboardRenderJob(pp paths.ProjectPaths, cfg config.Config, order playback.Order, collName string, coll project.Collection, cvIdx int, rows []csvplan.CollectionRow, all bool, events chan<- dashboardJobEvent) {
	defer close(events)
	ctx := context.Background()
	if err := pp.EnsureCollectionDirs(cfg); err != nil {
		events <- jobCompletedEvent{label: "Render", err: err}
		return
	}
	idx, err := cache.Load(pp)
	if err != nil {
		events <- jobCompletedEvent{label: "Render", err: err}
		return
	}
	resolver, err := project.NewCollectionResolver(cfg, pp)
	if err != nil {
		events <- jobCompletedEvent{label: "Render", err: err}
		return
	}
	targetColl := coll
	targetColl.Rows = append([]csvplan.CollectionRow(nil), rows...)
	collections := map[string]project.Collection{collName: targetColl}
	collectionClips, err := resolver.BuildCollectionClips(collections)
	if err != nil {
		events <- jobCompletedEvent{label: "Render", err: err}
		return
	}
	project.ApplySequenceEntryFades(cfg, collectionClips)
	// The model already holds the resolved order; annotating from it keeps
	// the dashboard's burned-in numbers identical to the CLI's.
	collectionClips = playback.AnnotateClips(order, collections, collectionClips)
	svc, err := render.NewService(ctx, pp, cfg, nil)
	if err != nil {
		events <- jobCompletedEvent{label: "Render", err: err}
		return
	}

	// Auto-fetch missing URL-backed sources, matching the CLI render path —
	// a dashboard render against an uncached source used to fail outright
	// instead of fetching it first.
	fetchLogger := log.New(io.Discard, "", 0)
	cacheSvc, cacheErr := cache.NewService(ctx, pp, fetchLogger, nil)
	if cacheErr != nil {
		events <- jobCompletedEvent{label: "Render", err: cacheErr}
		return
	}

	if all {
		events <- jobCollectionStatusEvent{collectionIdx: cvIdx, status: "rendering all"}
	}

	reporter := &dashboardRenderReporter{collectionIdx: cvIdx, events: events}
	jobResult, jobErr := job.RunCollectionJob(ctx, job.CollectionJobParams{
		Paths:         pp,
		Config:        cfg,
		Index:         idx,
		CacheService:  cacheSvc,
		RenderService: svc,
		Clips:         collectionClips,
		Reporter:      reporter,
		Concurrency:   max(1, min(runtime.NumCPU(), 2)),
		// `R` renders the collection in full, which makes this pass the
		// authority on that collection's render-state entries. `r` renders the
		// cursor row alone and is the authority on nothing, so it prunes
		// nothing — the zero scope.
		PruneScope: renderPruneScope(collName, all),
	})
	if jobErr != nil {
		events <- jobCompletedEvent{label: "Render", err: jobErr}
		return
	}
	for _, res := range jobResult.Results {
		if res.Err != nil {
			events <- jobCompletedEvent{label: "Render", err: res.Err}
			return
		}
	}
	label := "Render"
	if n := len(jobResult.Warnings); n > 0 {
		label = fmt.Sprintf("Render (%d warnings; first: %s)", n, jobResult.Warnings[0])
	}
	events <- jobCompletedEvent{label: label, err: nil}
}

type dashboardRenderReporter struct {
	collectionIdx int
	events        chan<- dashboardJobEvent
}

func (r *dashboardRenderReporter) Start(seg render.Segment) {
	r.events <- jobRowStatusEvent{collectionIdx: r.collectionIdx, rowIndex: seg.Clip.Row.Index, status: "rendering"}
}

func (r *dashboardRenderReporter) Progress(seg render.Segment, pct float64) {
	r.events <- jobRowStatusEvent{collectionIdx: r.collectionIdx, rowIndex: seg.Clip.Row.Index, status: fmt.Sprintf("rendering %d%%", int(pct*100))}
}

func (r *dashboardRenderReporter) Complete(res render.Result) {
	status := "rendered"
	if res.Skipped {
		status = "cached"
	}
	if res.Err != nil {
		status = "error"
	}
	r.events <- jobRowStatusEvent{collectionIdx: r.collectionIdx, rowIndex: res.TypeIndex, status: status}
}

func (r *dashboardRenderReporter) Fetching(clip project.CollectionClip) {
	r.events <- jobRowStatusEvent{collectionIdx: r.collectionIdx, rowIndex: clip.Clip.Row.Index, status: "fetching"}
}

func (r *dashboardRenderReporter) Fetched(clip project.CollectionClip, seg render.Segment) {
	r.events <- jobRowStatusEvent{collectionIdx: r.collectionIdx, rowIndex: clip.Clip.Row.Index, status: "fetched"}
}

func (r *dashboardRenderReporter) FetchError(clip project.CollectionClip, err error) {
	r.events <- jobRowStatusEvent{collectionIdx: r.collectionIdx, rowIndex: clip.Clip.Row.Index, status: "note:ERROR - " + strings.TrimSpace(err.Error())}
}

func (m Model) processDeleteTimelineOutput() Model {
	v := m.timelineView
	if !v.concatExists {
		return m
	}
	if err := os.Remove(v.concatPath); err != nil && !os.IsNotExist(err) {
		m.statusMsg = fmt.Sprintf("Remove error: %v", err)
		return m
	}
	v.concatPath, v.concatExists, v.concatSize, v.concatModTime = findConcatOutput(m.pp.Root)
	m.timelineView = v
	m.statusMsg = "Removed output"
	return m
}

// processAddRow adds a new row to the active collection.
// cleanYouTubeURL strips playlist, radio, and tracking parameters from YouTube URLs,
// keeping only the video ID.
func cleanYouTubeURL(raw string) string {
	raw = strings.TrimSpace(raw)

	// Handle youtu.be short links — strip query params entirely.
	if strings.HasPrefix(raw, "https://youtu.be/") || strings.HasPrefix(raw, "http://youtu.be/") {
		if base, _, ok := strings.Cut(raw, "?"); ok {
			return base
		}
		return raw
	}

	// Handle youtube.com/watch?v=... — keep only the v parameter.
	if !strings.Contains(raw, "youtube.com/watch") {
		return raw
	}
	base, query, ok := strings.Cut(raw, "?")
	if !ok {
		return raw
	}

	// Parse v= parameter manually (avoid net/url import for this).
	videoID := ""
	for param := range strings.SplitSeq(query, "&") {
		if strings.HasPrefix(param, "v=") {
			videoID = param[2:]
			break
		}
	}
	if videoID == "" {
		return raw
	}
	return base + "?v=" + videoID
}

func (m Model) processAddRow(value string) (tea.Model, tea.Cmd) {
	cvIdx := m.activeView - 1
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m, nil
	}

	collName := m.collectionNames[cvIdx]
	coll := m.collections[collName]

	if path, ok := resolveLocalVideoFile(value); ok {
		return m.addSingleCollectionRow(cvIdx, path)
	}

	if looksLikeBatchImport(value) {
		rows, format, err := csvplan.ImportCollectionText(value, project.CollectionOptionsForConfig(coll))
		if err != nil {
			m = m.setCollectionCursorNote(cvIdx, fmt.Sprintf("import failed: %v", err))
			return m, nil
		}

		deduped, skipped := project.DedupeImportedRows(coll, rows)
		coll = project.AppendCollectionRows(coll, deduped)
		if err := project.WriteCollectionPlan(coll); err != nil {
			m = m.setCollectionCursorNote(cvIdx, fmt.Sprintf("write error: %v", err))
			return m, nil
		}

		m.collections[collName] = coll
		m = reloadCollection(m, cvIdx)
		if len(deduped) > 0 {
			m.collectionViews[cvIdx].cursor = len(m.collectionViews[cvIdx].rows) - 1
			m.collectionViews[cvIdx].autoScroll()
		}
		note := fmt.Sprintf("imported %d rows from %s", len(deduped), format)
		if skipped > 0 {
			note = fmt.Sprintf("imported %d rows from %s, skipped %d duplicates", len(deduped), format, skipped)
		}
		m = m.setCollectionCursorNote(cvIdx, note)
		return m, nil
	}

	return m.addSingleCollectionRow(cvIdx, value)
}

// addSingleCollectionRow is the raw-value add path: a URL, a local file path,
// or (now only in legacy callers) arbitrary text. It builds a row, pre-applies
// cache metadata when the link is already known, and delegates the write to
// addCollectionRow. The outcome is derived from the row state rather than a
// boolean parameter: adding a single clip always exits add mode afterward
// (press "a" again for another), but still fires an async probe for unknown
// URLs and flows into inline-edit on the first empty title/artist field.
func (m Model) addSingleCollectionRow(cvIdx int, value string) (tea.Model, tea.Cmd) {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m, nil
	}

	if path, ok := resolveLocalVideoFile(value); ok {
		value = path
	} else {
		value = cleanYouTubeURL(strings.TrimSpace(value))
	}
	if value == "" {
		return m, nil
	}

	coll := m.collections[m.collectionNames[cvIdx]]
	newRow := project.BuildCollectionRow(coll, value)

	cached := false
	lookup := m.cacheLookupFor(cvIdx)
	if match, ok := findCachedSongByLink(m.cacheIdx, value, lookup); ok {
		applySuggestionToRow(coll, &newRow, match)
		cached = true
	}

	outcome := addRowOutcome{stayInAddMode: false, editOnEmptyFields: true}
	switch {
	case cached:
		outcome.note = fmt.Sprintf("recognized cached link %s", value)
	case isURL(value):
		outcome.probeURL = value
	default:
		outcome.note = "added"
	}
	return m.addCollectionRow(cvIdx, newRow, outcome)
}

// cacheLookupFor returns the field map + search field list to use for add-clip
// lookups against this collection. Falls back to defaults when the collection
// is out of range or has no field_map declared.
func (m Model) cacheLookupFor(cvIdx int) cacheLookup {
	var fieldMap map[string][]string
	if cvIdx >= 0 && cvIdx < len(m.collectionNames) {
		if collCfg, ok := m.cfg.Collections[m.collectionNames[cvIdx]]; ok {
			fieldMap = collCfg.ResolveCollectionFieldMap()
		}
	}
	if fieldMap == nil {
		fieldMap = config.DefaultCollectionFieldMap()
	}
	return cacheLookup{
		fieldMap:     fieldMap,
		searchFields: append([]string(nil), m.cfg.Cache.Ytdlp.SearchFields...),
	}
}

func looksLikeBatchImport(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}

	lines := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == '\n' || r == '\r'
	})
	if len(lines) > 1 {
		return true
	}
	if strings.HasPrefix(trimmed, "- ") {
		return true
	}
	firstLine := trimmed
	if len(lines) == 1 {
		firstLine = strings.TrimSpace(lines[0])
	}
	return strings.Contains(firstLine, ",") || strings.Contains(firstLine, "\t")
}

// processDeleteRow deletes the row at the cursor in the active collection.
func (m Model) processDeleteRow() (tea.Model, tea.Cmd) {
	cvIdx := m.activeView - 1
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m, nil
	}

	v := m.collectionViews[cvIdx]
	if len(v.rows) == 0 {
		return m, nil
	}

	idx := v.cursor
	v.rows = append(v.rows[:idx], v.rows[idx+1:]...)

	for i := range v.rows {
		v.rows[i].Index = i + 1
	}

	if v.cursor >= len(v.rows) && v.cursor > 0 {
		v.cursor = len(v.rows) - 1
	}
	m.collectionViews[cvIdx] = v

	m = writeCollection(m, cvIdx)
	m = reResolve(m)
	if len(m.collectionViews[cvIdx].rows) > 0 {
		m = m.setCollectionCursorNote(cvIdx, "removed row")
	}
	return m, nil
}

// processDuplicateRow duplicates the selected row and appends the copy to the
// end of the active collection.
func (m Model) processDuplicateRow(cvIdx int) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}

	collName := m.collectionNames[cvIdx]
	coll := m.collections[collName]
	if len(coll.Rows) == 0 {
		return m
	}

	sourceIdx := m.collectionViews[cvIdx].cursor
	if sourceIdx < 0 || sourceIdx >= len(coll.Rows) {
		return m
	}

	coll = project.DuplicateCollectionRow(coll, sourceIdx)
	m.collections[collName] = coll

	v := m.collectionViews[cvIdx]
	v.rows = coll.Rows
	v.cursor = len(v.rows) - 1
	v.autoScroll()
	m.collectionViews[cvIdx] = v

	m = writeCollection(m, cvIdx)
	m = reResolve(m)
	m = m.setCollectionCursorNote(cvIdx, fmt.Sprintf("duplicated row %d", sourceIdx+1))
	return m
}

// processDeleteCacheEntry removes the cache entry at the cursor.
func (m Model) processDeleteCacheEntry() (tea.Model, tea.Cmd) {
	if m.cacheIdx == nil {
		return m, nil
	}

	entries := m.cacheView.entries()
	if m.cacheView.cursor >= len(entries) {
		return m, nil
	}

	entry := entries[m.cacheView.cursor]
	idxEntry, ok := m.cacheIdx.GetByIdentifier(entry.Identifier)
	if !ok {
		m = m.setCacheCursorNote("entry not found in index")
		return m, nil
	}

	if _, err := cache.RemoveOwnedFile(idxEntry); err != nil {
		m = m.setCacheCursorNote(fmt.Sprintf("remove file: %v", err))
		return m, nil
	}

	// Remove from index and all referencing links.
	m.cacheIdx.DeleteEntry(entry.Identifier)
	for link, target := range m.cacheIdx.Links {
		if target == entry.Identifier {
			m.cacheIdx.DeleteLink(link)
		}
	}

	if err := cache.Save(m.pp, m.cacheIdx); err != nil {
		m = m.setCacheCursorNote(fmt.Sprintf("save index: %v", err))
		return m, nil
	}

	title := entry.Label()

	m = reloadState(m)
	if m.cacheView.cursor >= len(m.cacheView.entries()) && m.cacheView.cursor > 0 {
		m.cacheView.cursor--
	}
	if len(m.cacheView.entries()) > 0 {
		m = m.setCacheCursorNote(fmt.Sprintf("removed %s", title))
	}

	return m, nil
}

// reindexAndWriteCollection re-indexes rows and writes the plan file.
func reindexAndWriteCollection(m Model, cvIdx int) Model {
	v := m.collectionViews[cvIdx]
	for i := range v.rows {
		v.rows[i].Index = i + 1
	}
	m.collectionViews[cvIdx] = v
	m = writeCollection(m, cvIdx)
	m = reResolve(m)
	return m
}

// writeCollection writes the collection's plan file back to disk.
func writeCollection(m Model, cvIdx int) Model {
	collName := m.collectionNames[cvIdx]
	coll := m.collections[collName]
	v := m.collectionViews[cvIdx]
	oldCursor := v.cursor
	oldScrollTop := v.scrollTop
	oldEditing := v.editing
	oldEditFieldIdx := v.editFieldIdx
	oldEditValue := v.editValue
	oldEditCursor := v.editCursor
	oldEditHint := v.editHint
	oldAddFocus := v.addFocus
	oldAddBuffer := v.addBuffer
	oldAddCursor := v.addCursor
	oldAddHint := v.addHint
	oldAddSuggestions := append([]songSuggestion(nil), v.addSuggestions...)
	oldAddSelected := v.addSelected

	coll.Rows = v.rows
	if coll.PlanFormat != "yaml" {
		coll.Headers = csvplan.MergeHeaders(coll.Headers, v.rows)
	}
	err := project.WriteCollectionPlan(coll)

	if err != nil {
		m.statusMsg = fmt.Sprintf("Write error: %v", err)
		return m
	}

	m.collections[collName] = coll
	m = reloadCollection(m, cvIdx)
	v = m.collectionViews[cvIdx]
	v.cursor = min(oldCursor, max(0, len(v.rows)-1))
	v.scrollTop = oldScrollTop
	v.editing = oldEditing
	v.editFieldIdx = oldEditFieldIdx
	v.editValue = oldEditValue
	v.editCursor = oldEditCursor
	v.editHint = oldEditHint
	v.addFocus = oldAddFocus
	v.addBuffer = oldAddBuffer
	v.addCursor = oldAddCursor
	v.addHint = oldAddHint
	v.addSuggestions = oldAddSuggestions
	v.addSelected = oldAddSelected
	v.autoScroll()
	m.collectionViews[cvIdx] = v
	return m
}

// maybeAutoRenderRow brings a single row's rendered segment back in sync in
// the background when the `tui.auto_rerender` config toggle is on: an
// uncached row is fetched first, and a cached-but-unrendered or stale row is
// rendered. Covers both edits to an already-rendered row (goes stale) and a
// freshly added row (starts uncached/unrendered) with the same logic — the
// fetch-completion and render-completion paths both drain the pending queue
// below, so a new row's fetch chains straight into its render.
func maybeAutoRenderRow(m Model, cvIdx int, rowIndex int) Model {
	if !m.cfg.TUI.AutoRerender {
		return m
	}
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	v := m.collectionViews[cvIdx]
	for i, row := range v.rows {
		if row.Index != rowIndex {
			continue
		}
		if i >= len(v.states) {
			return m
		}
		switch v.states[i] {
		case rowStale, rowNotRendered:
			if m.job.active {
				m.pendingAutoRerenders = append(m.pendingAutoRerenders, pendingAutoRerender{cvIdx: cvIdx, rowIndex: rowIndex})
				return m
			}
			return m.startCollectionRenderJob(cvIdx, []csvplan.CollectionRow{row}, false)
		case rowNotCached:
			if m.job.active {
				m.pendingAutoRerenders = append(m.pendingAutoRerenders, pendingAutoRerender{cvIdx: cvIdx, rowIndex: rowIndex})
				return m
			}
			return m.startCollectionFetchJob(cvIdx, []csvplan.CollectionRow{row}, false)
		default:
			return m
		}
	}
	return m
}

// drainPendingAutoRerenders starts a queued auto-render left over from a row
// needing attention while another job was already in flight — including a
// freshly fetched row whose next step is to render. Only one job can run at
// a time, so this starts at most one and leaves the rest queued.
func drainPendingAutoRerenders(m Model) Model {
	for len(m.pendingAutoRerenders) > 0 {
		next := m.pendingAutoRerenders[0]
		m.pendingAutoRerenders = m.pendingAutoRerenders[1:]
		before := m.job.active
		m = maybeAutoRenderRow(m, next.cvIdx, next.rowIndex)
		if m.job.active && !before {
			return m
		}
	}
	return m
}

func (m Model) selectedAddClipSuggestion(cvIdx int, query string, lookup cacheLookup) (songSuggestion, bool) {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return songSuggestion{}, false
	}
	v := m.collectionViews[cvIdx]
	if len(v.addSuggestions) > 0 && v.addSelected >= 0 && v.addSelected < len(v.addSuggestions) {
		return v.addSuggestions[v.addSelected], true
	}
	return bestCachedSongMatch(m.cacheIdx, query, lookup)
}

// reResolve re-resolves the timeline after mutations.
func reResolve(m Model) Model {
	m = syncPlaybackOrder(m)

	m.summaries = buildSummaries(m.collections, m.collectionNames, m.cacheIdx, m.pp, m.cfg, m.positions(), m.renderState, m.srcCache)
	m.cacheStatus = buildCacheStatus(m.cfg, m.collections, m.positions(), m.cacheIdx, m.pp, m.srcCache)
	oldW, oldH := m.cacheView.termWidth, m.cacheView.termHeight
	oldShowAll := m.cacheView.showAll
	m.cacheView = newCacheView(m.cfg, m.cacheIdx, buildCollectionLinks(m.collections))
	m.cacheView.termWidth = oldW
	m.cacheView.termHeight = oldH
	m.cacheView.showAll = oldShowAll
	return m
}

// resolveVideoPath finds the cached or local file path for a collection row.
func (m Model) resolveVideoPath(row csvplan.CollectionRow) string {
	return resolveSourcePath(m.cacheIdx, m.pp.Root, row)
}

// reloadState reloads cache index and render state from disk (after render/concat).
func reloadState(m Model) Model {
	idx, _ := cache.Load(m.pp)
	rs, _ := state.Load(m.pp.RenderStateFile)
	m.cacheIdx = idx
	m.renderState = rs
	oldW, oldH := m.cacheView.termWidth, m.cacheView.termHeight
	oldShowAll := m.cacheView.showAll
	m.cacheView = newCacheView(m.cfg, idx, buildCollectionLinks(m.collections))
	m.cacheView.termWidth = oldW
	m.cacheView.termHeight = oldH
	m.cacheView.showAll = oldShowAll
	pos := m.positions()
	m.summaries = buildSummaries(m.collections, m.collectionNames, idx, m.pp, m.cfg, pos, rs, m.srcCache)
	m.cacheStatus = buildCacheStatus(m.cfg, m.collections, pos, idx, m.pp, m.srcCache)
	for i := range m.collectionNames {
		collName := m.collectionNames[i]
		coll := m.collections[collName]
		m.collectionViews[i].states = computeRowStates(coll, m.pp, m.cfg, pos, idx, rs, m.srcCache)
	}
	return m
}

func (m Model) refreshFromDisk() Model {
	activeName := ""
	if m.activeView >= 0 && m.activeView < len(m.viewNames) {
		activeName = m.viewNames[m.activeView]
	}

	cfg, err := config.Load(m.pp.ConfigFile)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Refresh error: %v", err)
		return m
	}

	pp := paths.ApplyConfig(m.pp, cfg)
	pp = paths.ApplyLibrary(pp, cfg.LibraryShared(), cfg.LibraryPath())

	resolver, err := project.NewCollectionResolver(cfg, pp)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Refresh error: %v", err)
		return m
	}

	collections, err := resolver.LoadCollections()
	if err != nil {
		m.statusMsg = fmt.Sprintf("Refresh error: %v", err)
		return m
	}

	idx, _ := cache.Load(pp)
	rs, _ := state.Load(pp.RenderStateFile)

	var timeline []project.TimelineEntry
	if len(cfg.Timeline.Sequence) > 0 {
		placements, err := playback.OrderedPlacements(pp.Root, cfg, collections)
		if err != nil {
			m.statusMsg = fmt.Sprintf("Refresh error: %v", err)
			return m
		}
		timeline = project.EntriesFromPlacements(placements)
	}

	refreshed := NewModel(cfg, pp, collections, timeline, idx, rs, m.toolWarning, m.toolStatuses)
	refreshed.termWidth = m.termWidth
	refreshed.termHeight = m.termHeight
	refreshed.tick = m.tick
	refreshed.mode = modeNormal
	refreshed.statusMsg = "Refreshed from disk"
	if refreshed.termWidth > 0 || refreshed.termHeight > 0 {
		refreshed.timelineView.termWidth = refreshed.termWidth
		refreshed.timelineView.termHeight = refreshed.termHeight
		refreshed.cacheView.termWidth = refreshed.termWidth
		refreshed.cacheView.termHeight = refreshed.termHeight
		refreshed.toolsView.termWidth = refreshed.termWidth
		refreshed.toolsView.termHeight = refreshed.termHeight
		for i := range refreshed.collectionViews {
			refreshed.collectionViews[i].termWidth = refreshed.termWidth
			refreshed.collectionViews[i].termHeight = refreshed.termHeight
			refreshed.collectionViews[i].tick = refreshed.tick
		}
	}

	refreshed.activeView = 0
	for i, name := range refreshed.viewNames {
		if name == activeName {
			refreshed.activeView = i
			break
		}
	}

	return refreshed
}

// saveConfigAndReResolve writes the config and re-resolves the timeline.
func saveConfigAndReResolve(m Model) Model {
	// Validate config before writing.
	validations := m.cfg.ValidateStrict(m.pp.Root, render.ValidSegmentTokens())
	var errs []string
	for _, v := range validations {
		if v.Level == "error" {
			errs = append(errs, v.Message)
		}
	}
	if len(errs) > 0 {
		m.statusMsg = fmt.Sprintf("Config validation error: %s", strings.Join(errs, "; "))
		return m
	}

	if err := config.Save(m.pp.ConfigFile, m.cfg); err != nil {
		m.statusMsg = fmt.Sprintf("Config write error: %v", err)
		return m
	}
	m.timelineView.sequence = m.cfg.Timeline.Sequence
	return reResolve(m)
}

// reloadCollection reloads a collection from disk (after editor exit).
func reloadCollection(m Model, cvIdx int) Model {
	collName := m.collectionNames[cvIdx]
	coll := m.collections[collName]

	opts := project.CollectionOptionsForConfig(coll)

	var rows []csvplan.CollectionRow
	var err error
	if coll.PlanFormat == "yaml" {
		result, yamlErr := csvplan.LoadCollectionYAML(coll.Plan, opts)
		rows = result.Rows
		coll.Headers = csvplan.MergeHeaders(result.Columns, rows)
		coll.Defaults = result.Defaults
		err = yamlErr
	} else {
		rows, err = csvplan.LoadCollection(coll.Plan, opts)
		if err == nil {
			readHeaders, delimiter, err2 := csvplan.ReadHeaders(coll.Plan)
			if err2 != nil {
				err = err2
			} else {
				coll.Headers = csvplan.MergeHeaders(readHeaders, rows)
				coll.Delimiter = delimiter
			}
		}
	}

	if err != nil {
		m.statusMsg = fmt.Sprintf("Reload error: %v", err)
		return m
	}

	coll.Rows = rows
	m.collections[collName] = coll
	m.collectionViews[cvIdx].rows = rows
	m.collectionViews[cvIdx].columns = discoverColumns(rows, coll.Headers)
	m.collectionViews[cvIdx].states = computeRowStates(coll, m.pp, m.cfg, m.positions(), m.cacheIdx, m.renderState, m.srcCache)
	if m.collectionViews[cvIdx].cursor >= len(rows) {
		m.collectionViews[cvIdx].cursor = max(0, len(rows)-1)
	}

	return reResolve(m)
}

// markRowRenderedLive flips one row's in-memory state to rendered and bumps its
// collection's summary count, so row color and the "rendered: N/M" header tick
// up as each segment finishes instead of only at job completion (reloadState).
func markRowRenderedLive(m Model, cvIdx, rowIndex int) Model {
	if cvIdx < 0 || cvIdx >= len(m.collectionViews) {
		return m
	}
	v := &m.collectionViews[cvIdx]
	for i, row := range v.rows {
		if row.Index != rowIndex {
			continue
		}
		if i >= len(v.states) || v.states[i] == rowRendered {
			return m
		}
		v.states[i] = rowRendered
		if cvIdx < len(m.collectionNames) {
			collName := m.collectionNames[cvIdx]
			if s, ok := m.summaries[collName]; ok {
				s.Rendered++
				s.Missing = s.Total - s.Rendered
				m.summaries[collName] = s
			}
		}
		return m
	}
	return m
}

// buildSummaries computes per-collection cache/render counts.
// buildSummaries counts cached and rendered rows per collection. src carries
// the same memo computeRowStates uses, for the same reason: this recomputes
// on every refresh and must not re-stat sources that cannot have changed.
func buildSummaries(collections map[string]project.Collection, names []string, idx *cache.Index, pp paths.ProjectPaths, cfg config.Config, pos playback.PositionIndex, rs *state.RenderState, src *sourceCache) map[string]collectionSummary {
	summaries := make(map[string]collectionSummary, len(names))
	for _, name := range names {
		coll := collections[name]
		s := collectionSummary{Total: len(coll.Rows)}

		for _, row := range coll.Rows {
			link := strings.TrimSpace(row.Link)
			cached := false

			if isURL(link) {
				if idx != nil {
					_, cached = idx.LookupLink(link)
				}
			} else {
				cached = src.resolve(idx, pp.Root, row) != ""
			}

			if cached {
				s.Cached++
			} else {
				s.CacheMissing++
			}
		}

		// Count rendered segments using the same state classification as collectionView.
		states := computeRowStates(coll, pp, cfg, pos, idx, rs, src)
		for _, state := range states {
			if state == rowRendered {
				s.Rendered++
			}
		}
		s.Missing = s.Total - s.Rendered

		summaries[name] = s
	}
	return summaries
}

// buildCacheStatus builds a playback-readiness map keyed by "collection:index"
// (collection rows) or "file:path" (inline timeline file entries). For
// collection rows, values are "rendered" (the trimmed/overlaid segment
// Shift+V/v would play exists at this playback position), "misnumbered" (a
// segment exists but was rendered while the row sat elsewhere in the order,
// so its burned-in number is stale — still played in preference to the raw
// source, since the clip and its length are right), "cached" (no rendered
// segment at any position, but the raw/uncut source exists and would be used
// as a fallback), or "missing" (nothing playable). Inline file entries have no meaningfully-better
// "rendered" state for preview purposes — an inline file plays as-is either
// way, untrimmed and without overlays — so they're binary: "rendered" (the
// file exists) or "missing" (it doesn't).
func buildCacheStatus(cfg config.Config, collections map[string]project.Collection, pos playback.PositionIndex, idx *cache.Index, pp paths.ProjectPaths, src *sourceCache) map[string]string {
	status := make(map[string]string)
	scan := newSegmentScanner()
	for name, coll := range collections {
		for _, row := range coll.Rows {
			key := fmt.Sprintf("%s:%d", name, row.Index)
			rendered, numbered := resolveRenderedSegmentPath(scan, pp, cfg, pos, name, coll, row)
			raw := src.resolve(idx, pp.Root, row)
			status[key] = playbackReadiness(rendered, numbered, raw)
		}
	}
	for _, entry := range cfg.Timeline.Sequence {
		if entry.File == "" {
			continue
		}
		raw := render.ResolveInlineFilePath(pp.Root, entry.File)
		state := "missing"
		if src.fileExists(raw) {
			state = "rendered"
		}
		status["file:"+entry.File] = state
	}
	return status
}

// playbackReadiness classifies a rendered/raw path pair into buildCacheStatus's
// four states. Both paths are expected to already be existence-validated —
// segmentScanner.find and resolveSourcePath each return "" when nothing is on
// disk.
//
// "misnumbered" is the middle state: a segment rendered while the row sat at a
// different playback position. The clip and its length are right and only the
// burned-in number is stale, which makes it a much better preview than the
// uncut source, so it ranks above "cached".
func playbackReadiness(renderedPath string, numbered bool, rawPath string) string {
	if renderedPath != "" {
		if numbered {
			return "rendered"
		}
		return "misnumbered"
	}
	if rawPath != "" {
		return "cached"
	}
	return "missing"
}

func buildCollectionLinks(collections map[string]project.Collection) map[string]string {
	collLinks := make(map[string]string)
	for name, coll := range collections {
		for _, row := range coll.Rows {
			link := strings.TrimSpace(row.Link)
			if link != "" {
				collLinks[link] = name
			}
		}
	}
	return collLinks
}

// deleteWordBackward returns the position where word deletion should start.
// It also returns the end position (where to stop deleting) to preserve trailing spaces.
// This supports both space-separated and camelCase words.
func deleteWordBackward(value string, cursor int) int {
	if cursor <= 0 {
		return 0
	}

	pos := cursor - 1

	// Skip trailing spaces (to preserve them in the output)
	for pos >= 0 && (value[pos] == ' ' || value[pos] == '\t' || value[pos] == '\n') {
		pos--
	}

	if pos < 0 {
		return 0
	}

	// Skip back over word characters
	for pos >= 0 {
		ch := value[pos]
		if !isWordChar(ch) {
			break
		}

		// Stop at camelCase boundaries (uppercase letter preceded by lowercase)
		if pos > 0 && (ch >= 'A' && ch <= 'Z') {
			prevChar := value[pos-1]
			if (prevChar >= 'a' && prevChar <= 'z') || (prevChar >= '0' && prevChar <= '9') || prevChar == '_' {
				// This is a camelCase boundary; return pos to include this uppercase letter
				return pos
			}
		}

		pos--
	}

	return pos + 1
}

// isWordChar returns true if the byte is part of a word (alphanumeric or underscore)
func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '_'
}

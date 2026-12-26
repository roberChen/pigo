package tui

// maxSubagentStatusRows bounds the bottom status area independently of the
// number of live jobs. A taller list is windowed around its selected/target row.
const maxSubagentStatusRows = 6

// bottomChromeLayout is the single bottom-geometry value shared by relayout,
// rendering, hit testing, and the frame tests. previewContentRows counts only
// body slots; previewRows includes its header and hint.
//
// D2 owns the preview renderer. D1 already allocates its exact slot so the
// status-area geometry and lifecycle contract do not change when it lands.
type bottomChromeLayout struct {
	statusMode         bool
	visible            []string
	overflow           int
	overflowRow        int
	previewContentRows int
	previewShown       bool
	statusRows         int
	drawerRows         int
	statusDrawer       bool
	previewHidden      bool
}

func (l bottomChromeLayout) previewRows() int {
	if !l.previewShown {
		return 0
	}
	return 1 + l.previewContentRows + 1
}

func (l bottomChromeLayout) totalRows() int {
	return l.statusRows + l.previewRows() + l.drawerRows
}

// bottomChrome computes bottom geometry without consulting input.Height behind
// the caller's back. In particular, a fullscreen composer passes inputRows=0:
// its own size is derived from the returned chrome, so the dependency is
// composer -> chrome, never chrome -> composer -> chrome.
func (m Model) bottomChrome(inputRows int) bottomChromeLayout {
	active := m.subagents.active()
	if active == 0 {
		// Keep the classic path exactly equivalent to the pre-status-area shell.
		// statusPanelHeight/statusPanelCapacity intentionally remain unchanged.
		return bottomChromeLayout{
			statusRows:   1,
			drawerRows:   m.statusPanelHeight(),
			statusDrawer: m.statusPanel.open(),
		}
	}

	otherFixed := inputRows + m.bottomChromeFixedRows()
	avail := m.height - otherFixed
	wantPreview := m.inspector.mode == inspectorPreview && m.inspector.targetID != ""
	if avail <= 0 {
		return bottomChromeLayout{statusMode: true, previewHidden: wantPreview}
	}

	desired := min(active, maxSubagentStatusRows, max(1, m.height/3))
	overflowRow := 0
	if desired < active {
		overflowRow = 1
	}
	wantContent := 0
	if wantPreview {
		wantContent = min(8, max(1, m.height/4))
	}
	chrome := desired + overflowRow
	if wantPreview {
		chrome += 2 + wantContent
	}

	// Deterministic degradation: preview body, status rows, overflow summary,
	// preview, then finally the status rows themselves. The preview header and
	// hint remain useful even when there are zero body slots.
	for chrome > avail && wantPreview && wantContent > 0 {
		wantContent--
		chrome--
	}
	for chrome > avail && desired > 1 {
		desired--
		chrome--
		if desired < active && overflowRow == 0 {
			overflowRow = 1
			chrome++
		}
	}
	if chrome > avail && overflowRow > 0 {
		overflowRow = 0
		chrome--
	}
	previewShown := wantPreview
	previewHidden := false
	if chrome > avail && previewShown {
		chrome -= 2 + wantContent
		previewShown = false
		previewHidden = true
		wantContent = 0
	}
	if chrome > avail {
		desired = 0
		overflowRow = 0
	}

	l := bottomChromeLayout{
		statusMode:         true,
		overflowRow:        overflowRow,
		previewContentRows: wantContent,
		previewShown:       previewShown,
		statusRows:         desired + overflowRow,
		previewHidden:      previewHidden,
	}
	if desired > 0 {
		l.visible = m.subagentStatusWindow(desired)
	}
	l.overflow = max(0, active-len(l.visible))
	if l.overflow == 0 {
		l.overflowRow = 0
		l.statusRows = len(l.visible)
	}
	return l
}

// bottomChromeFixedRows counts every non-bottom component other than the
// transcript. It does not include inputRows; the caller supplies that explicitly.
func (m Model) bottomChromeFixedRows() int {
	rows := m.menu.rows() + m.picker.rows() + m.modelPicker.rows() + m.skillPicker.rows() +
		m.skillArgForm.rows() + m.mcpPicker.rows() + m.skillChipsRows() +
		m.ask.rows(m.theme, m.width, m.height) + m.permission.rows(m.theme, m.width, m.height) +
		promptQueueRows(m.queuedPrompts())
	if m.running || m.compacting.active {
		rows++
	}
	return rows
}

func (m Model) bottomChromeLayout() bottomChromeLayout {
	inputRows := m.input.Height()
	if m.input.Fullscreen() {
		inputRows = 0
	}
	return m.bottomChrome(inputRows)
}

func (m Model) bottomChromeHeight() int { return m.bottomChromeLayout().totalRows() }

// Package visual generates deterministic, sandbox-isolated visual evidence (screenshots,
// author media, real SVG icon diffs, and clearly-labeled schematic storyboards) for PR audits.
package visual

import (
	"fmt"
	"strings"
)

const (
	maxStoryboardTitleRunes = 42
	maxStoryboardItems      = 5
	maxStoryboardItemRunes  = 48
	maxStoryboardSteps      = 5
	maxStepLabelRunes       = 24
	maxStepActionRunes      = 48
	maxStepHighlightRunes   = 48

	defaultBeforeTitle = "改前（当前版本）"
	defaultAfterTitle  = "改后（本次改动）"

	schematicBadgeBeforeAfter = "交互示意图 · 依据代码改动自动生成（非实机像素）"
	schematicBadgeStepFrame   = "交互演示示意 · 依据代码生成（非实机）"
)

// Storyboard is the structured Chinese visual narrative produced by the audit roles.
// All fields are bounded and sanitized by NormalizeStoryboard before any rendering.
type Storyboard struct {
	Title        string   `json:"title"`
	BeforeTitle  string   `json:"before_title"`
	BeforePoints []string `json:"before_points"`
	BeforeUI     []string `json:"before_ui"`
	AfterTitle   string   `json:"after_title"`
	AfterPoints  []string `json:"after_points"`
	AfterUI      []string `json:"after_ui"`
	Steps        []Step   `json:"steps"`
}

// Step describes one interaction step of the schematic animation.
type Step struct {
	Label     string   `json:"label"`
	Action    string   `json:"action"`
	UIState   []string `json:"ui_state"`
	Highlight string   `json:"highlight"`
}

// Artifact is one validated visual file ready for Telegram delivery.
type Artifact struct {
	Kind     string `json:"kind"` // "photo" | "animation"
	Filename string `json:"filename"`
	Caption  string `json:"caption"`
	Source   string `json:"source"` // "preview_cmd" | "author" | "svg_diff" | "storyboard"
	SHA256   string `json:"sha256"`
	Bytes    int64  `json:"bytes"`
}

// NormalizeStoryboard trims whitespace, bounds counts and lengths, fills default card titles,
// and reports false when the storyboard carries no substantive visual content.
func NormalizeStoryboard(sb *Storyboard) (*Storyboard, bool) {
	if sb == nil {
		return nil, false
	}
	out := &Storyboard{
		Title:       clipRunes(cleanInline(sb.Title), maxStoryboardTitleRunes),
		BeforeTitle: clipRunes(cleanInline(sb.BeforeTitle), maxStoryboardTitleRunes),
		AfterTitle:  clipRunes(cleanInline(sb.AfterTitle), maxStoryboardTitleRunes),
	}
	out.BeforePoints = cleanItemList(sb.BeforePoints)
	out.BeforeUI = cleanItemList(sb.BeforeUI)
	out.AfterPoints = cleanItemList(sb.AfterPoints)
	out.AfterUI = cleanItemList(sb.AfterUI)
	for _, st := range sb.Steps {
		if len(out.Steps) >= maxStoryboardSteps {
			break
		}
		step := Step{
			Label:     clipRunes(cleanInline(st.Label), maxStepLabelRunes),
			Action:    clipRunes(cleanInline(st.Action), maxStepActionRunes),
			UIState:   cleanItemList(st.UIState),
			Highlight: clipRunes(cleanInline(st.Highlight), maxStepHighlightRunes),
		}
		if step.Label == "" && step.Action == "" && step.Highlight == "" && len(step.UIState) == 0 {
			continue
		}
		out.Steps = append(out.Steps, step)
	}
	if out.BeforeTitle == "" {
		out.BeforeTitle = defaultBeforeTitle
	}
	if out.AfterTitle == "" {
		out.AfterTitle = defaultAfterTitle
	}
	if len(out.BeforePoints) == 0 && len(out.BeforeUI) == 0 &&
		len(out.AfterPoints) == 0 && len(out.AfterUI) == 0 && len(out.Steps) == 0 {
		return nil, false
	}
	return out, true
}

func cleanItemList(items []string) []string {
	var out []string
	for _, it := range items {
		if len(out) >= maxStoryboardItems {
			break
		}
		v := clipRunes(cleanInline(it), maxStoryboardItemRunes)
		if v == "" {
			continue
		}
		out = append(out, v)
	}
	return out
}

func cleanInline(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func clipRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// xmlEscape escapes every dynamic string before embedding it into generated SVG markup so
// untrusted model/PR text can never inject elements, entities, or script content.
func xmlEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// runeUnits approximates rendered width: CJK/fullwidth runes count as 2 units, ASCII as 1.
func runeUnits(r rune) int {
	if r >= 0x2E80 || (r >= 0x1100 && r <= 0x115F) || (r >= 0xFF00 && r <= 0xFFEF) {
		return 2
	}
	return 1
}

// wrapSVGText breaks text into lines whose approximate rendered width never exceeds maxUnits.
func wrapSVGText(s string, maxUnits int) []string {
	if maxUnits < 2 {
		maxUnits = 2
	}
	var lines []string
	var cur []rune
	width := 0
	for _, r := range cleanInline(s) {
		w := runeUnits(r)
		if width+w > maxUnits && len(cur) > 0 {
			lines = append(lines, string(cur))
			cur = cur[:0]
			width = 0
		}
		cur = append(cur, r)
		width += w
	}
	if len(cur) > 0 {
		lines = append(lines, string(cur))
	}
	return lines
}

type svgTextLine struct {
	text  string
	y     int
	size  int
	fill  string
	bold  bool
	x     int
	extra string
}

func writeSVGText(b *strings.Builder, l svgTextLine) {
	weight := ""
	if l.bold {
		weight = ` font-weight="700"`
	}
	fmt.Fprintf(b, `<text x="%d" y="%d" font-size="%d" fill="%s"%s%s>%s</text>`+"\n",
		l.x, l.y, l.size, l.fill, weight, l.extra, xmlEscape(l.text))
}

func svgHeader() string {
	return `<?xml version="1.0" encoding="UTF-8"?>` + "\n"
}

const svgFontFamily = "Noto Sans CJK SC, Noto Sans CJK HK, Noto Sans CJK TC, sans-serif"

// RenderBeforeAfterSVG renders a deterministic 1200x760 dark high-contrast before/after
// schematic card. Every dynamic string is XML-escaped and wrapped by display width.
func RenderBeforeAfterSVG(sb Storyboard, repoName string, prNumber int) string {
	var b strings.Builder
	b.WriteString(svgHeader())
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="1200" height="760" viewBox="0 0 1200 760" font-family="%s">`+"\n", svgFontFamily)
	b.WriteString(`<rect x="0" y="0" width="1200" height="760" fill="#0f172a"/>` + "\n")

	repoLine := cleanInline(repoName)
	if repoLine == "" {
		repoLine = "repository"
	}
	writeSVGText(&b, svgTextLine{text: fmt.Sprintf("%s · PR #%d", repoLine, prNumber), x: 44, y: 44, size: 19, fill: "#94a3b8"})

	title := sb.Title
	if cleanInline(title) == "" {
		title = "界面与交互改动示意"
	}
	y := 88
	for i, line := range wrapSVGText(title, 34) {
		if i >= 2 {
			break
		}
		writeSVGText(&b, svgTextLine{text: line, x: 44, y: y + i*34, size: 28, fill: "#f8fafc", bold: true})
	}

	// Amber "schematic, not real pixels" badge.
	b.WriteString(`<rect x="666" y="24" width="494" height="42" rx="21" fill="#78350f" stroke="#f59e0b" stroke-width="2"/>` + "\n")
	writeSVGText(&b, svgTextLine{text: schematicBadgeBeforeAfter, x: 692, y: 52, size: 16, fill: "#fde68a", bold: true})

	beforeTitle := sb.BeforeTitle
	if cleanInline(beforeTitle) == "" {
		beforeTitle = defaultBeforeTitle
	}
	afterTitle := sb.AfterTitle
	if cleanInline(afterTitle) == "" {
		afterTitle = defaultAfterTitle
	}
	renderBeforeAfterCard(&b, 40, 140, 520, 580, "#2a1215", "#ef4444", "#fecaca", "#f87171", beforeTitle, sb.BeforeUI, sb.BeforePoints, false)
	renderBeforeAfterCard(&b, 640, 140, 520, 580, "#0f2a1d", "#22c55e", "#bbf7d0", "#4ade80", afterTitle, sb.AfterUI, sb.AfterPoints, true)

	// Center arrow.
	b.WriteString(`<path d="M566 430 L622 430 M606 410 L630 430 L606 450" fill="none" stroke="#38bdf8" stroke-width="7" stroke-linecap="round" stroke-linejoin="round"/>` + "\n")
	b.WriteString("</svg>\n")
	return b.String()
}

func renderBeforeAfterCard(b *strings.Builder, x, y, w, h int, fill, stroke, titleFill, accent, title string, ui, points []string, highlight bool) {
	fmt.Fprintf(b, `<rect x="%d" y="%d" width="%d" height="%d" rx="18" fill="%s" stroke="%s" stroke-width="2"/>`+"\n", x, y, w, h, fill, stroke)
	for i, line := range wrapSVGText(title, 30) {
		if i >= 2 {
			break
		}
		writeSVGText(b, svgTextLine{text: line, x: x + 28, y: y + 46 + i*28, size: 23, fill: titleFill, bold: true})
	}
	// Schematic window frame.
	winY := y + 78
	fmt.Fprintf(b, `<rect x="%d" y="%d" width="%d" height="150" rx="10" fill="#111827" stroke="#475569" stroke-width="2"/>`+"\n", x+28, winY, w-56)
	for i := 0; i < 3; i++ {
		fmt.Fprintf(b, `<circle cx="%d" cy="%d" r="5" fill="#64748b"/>`+"\n", x+50+i*18, winY+20)
	}
	if len(ui) == 0 {
		writeSVGText(b, svgTextLine{text: "（无界面元素示意）", x: x + 46, y: winY + 60, size: 16, fill: "#64748b"})
	}
	lineY := winY + 54
	for idx, item := range ui {
		lines := wrapSVGText("• "+item, 44)
		for _, line := range lines {
			if lineY > winY+140 {
				break
			}
			txtFill := "#e2e8f0"
			if highlight && idx == 0 {
				txtFill = "#bbf7d0"
			}
			writeSVGText(b, svgTextLine{text: line, x: x + 46, y: lineY, size: 17, fill: txtFill})
			lineY += 23
		}
	}
	// Bullet points list.
	ptY := winY + 186
	if len(points) == 0 {
		writeSVGText(b, svgTextLine{text: "（无要点说明）", x: x + 30, y: ptY, size: 16, fill: "#94a3b8"})
		return
	}
	for _, item := range points {
		for j, line := range wrapSVGText(item, 44) {
			if ptY > y+h-18 {
				return
			}
			prefix := ""
			if j == 0 {
				prefix = "• "
			}
			writeSVGText(b, svgTextLine{text: prefix + line, x: x + 30, y: ptY, size: 18, fill: "#e2e8f0"})
			ptY += 26
		}
		ptY += 8
	}
}

// RenderStepFrameSVG renders one deterministic 960x600 dark animation frame for the given
// storyboard step. stepIdx is clamped into range; dynamic text is XML-escaped and wrapped.
func RenderStepFrameSVG(sb Storyboard, stepIdx int, repoName string, prNumber int) string {
	var b strings.Builder
	b.WriteString(svgHeader())
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="960" height="600" viewBox="0 0 960 600" font-family="%s">`+"\n", svgFontFamily)
	b.WriteString(`<rect x="0" y="0" width="960" height="600" fill="#0f172a"/>` + "\n")

	repoLine := cleanInline(repoName)
	if repoLine == "" {
		repoLine = "repository"
	}
	writeSVGText(&b, svgTextLine{text: fmt.Sprintf("%s · PR #%d", repoLine, prNumber), x: 32, y: 38, size: 17, fill: "#94a3b8"})

	// Amber schematic badge.
	b.WriteString(`<rect x="556" y="18" width="376" height="38" rx="19" fill="#78350f" stroke="#f59e0b" stroke-width="2"/>` + "\n")
	writeSVGText(&b, svgTextLine{text: schematicBadgeStepFrame, x: 578, y: 43, size: 15, fill: "#fde68a", bold: true})

	steps := sb.Steps
	total := len(steps)
	var step Step
	if total > 0 {
		if stepIdx < 0 {
			stepIdx = 0
		}
		if stepIdx >= total {
			stepIdx = total - 1
		}
		step = steps[stepIdx]
	} else {
		stepIdx = 0
		total = 1
	}

	// Step progress bar.
	barX := 32
	barW := 896
	if total > 0 {
		gap := 10
		segW := (barW - gap*(total-1)) / total
		for i := 0; i < total; i++ {
			sx := barX + i*(segW+gap)
			fill := "#334155"
			txtFill := "#cbd5e1"
			if i == stepIdx {
				fill = "#f59e0b"
				txtFill = "#1f2937"
			}
			fmt.Fprintf(&b, `<rect x="%d" y="72" width="%d" height="34" rx="8" fill="%s"/>`+"\n", sx, segW, fill)
			label := ""
			if i < len(steps) {
				label = steps[i].Label
			}
			if label == "" {
				label = fmt.Sprintf("第 %d 步", i+1)
			}
			writeSVGText(&b, svgTextLine{text: clipRunes(label, 10), x: sx + 12, y: 95, size: 16, fill: txtFill, bold: i == stepIdx})
		}
	}

	// Action bar.
	b.WriteString(`<rect x="32" y="122" width="896" height="62" rx="12" fill="#1e293b" stroke="#f59e0b" stroke-width="2"/>` + "\n")
	actionText := "操作：" + step.Action
	if cleanInline(step.Action) == "" {
		actionText = "操作：（未提供具体操作步骤）"
	}
	actionLines := wrapSVGText(actionText, 46)
	if len(actionLines) == 0 {
		actionLines = []string{actionText}
	}
	if len(actionLines) > 2 {
		actionLines = actionLines[:2]
	}
	for i, line := range actionLines {
		writeSVGText(&b, svgTextLine{text: line, x: 52, y: 150 + i*24, size: 20, fill: "#fde68a", bold: true})
	}

	// Middle schematic window.
	b.WriteString(`<rect x="120" y="204" width="720" height="240" rx="14" fill="#111827" stroke="#64748b" stroke-width="2"/>` + "\n")
	for i := 0; i < 3; i++ {
		fmt.Fprintf(&b, `<circle cx="%d" cy="226" r="5" fill="#64748b"/>`+"\n", 146+i*16)
	}
	writeSVGText(&b, svgTextLine{text: "界面示意（非实机像素）", x: 190, y: 232, size: 15, fill: "#94a3b8"})
	ui := step.UIState
	if len(ui) == 0 {
		ui = sb.AfterUI
	}
	if len(ui) == 0 {
		ui = sb.BeforeUI
	}
	if len(ui) == 0 {
		writeSVGText(&b, svgTextLine{text: "（本步骤无界面元素示意）", x: 152, y: 290, size: 18, fill: "#64748b"})
	}
	uiY := 278
	for idx, item := range ui {
		for _, line := range wrapSVGText("• "+item, 52) {
			if uiY > 424 {
				break
			}
			fill := "#e2e8f0"
			if idx == 0 {
				fill = "#86efac"
			}
			writeSVGText(&b, svgTextLine{text: line, x: 152, y: uiY, size: 19, fill: fill})
			uiY += 26
		}
	}

	// Bottom effect highlight bar.
	b.WriteString(`<rect x="32" y="466" width="896" height="100" rx="12" fill="#14532d" stroke="#22c55e" stroke-width="2"/>` + "\n")
	highlightText := "变化效果：" + step.Highlight
	if cleanInline(step.Highlight) == "" {
		highlightText = "变化效果：（未提供效果说明）"
	}
	hlLines := wrapSVGText(highlightText, 44)
	if len(hlLines) > 2 {
		hlLines = hlLines[:2]
	}
	for i, line := range hlLines {
		writeSVGText(&b, svgTextLine{text: line, x: 52, y: 504 + i*28, size: 21, fill: "#dcfce7", bold: true})
	}

	b.WriteString("</svg>\n")
	return b.String()
}

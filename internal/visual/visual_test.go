package visual

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/sandbox"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), B: 0x40, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestGIF(t *testing.T) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	img := image.NewPaletted(image.Rect(0, 0, 2, 2), pal)
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestNormalizeStoryboard_TrimsBoundsDefaultsAndRejectsEmpty(t *testing.T) {
	if sb, ok := NormalizeStoryboard(nil); ok || sb != nil {
		t.Fatal("nil storyboard must normalize to (nil,false)")
	}
	if sb, ok := NormalizeStoryboard(&Storyboard{Title: "只有标题"}); ok || sb != nil {
		t.Fatal("title-only storyboard has no substantive content and must be rejected")
	}
	if sb, ok := NormalizeStoryboard(&Storyboard{BeforePoints: []string{"  ", "\t"}}); ok || sb != nil {
		t.Fatal("whitespace-only lists must normalize to (nil,false)")
	}

	longTitle := strings.Repeat("标", 100)
	var pts []string
	for i := 0; i < 9; i++ {
		pts = append(pts, "  要点"+strings.Repeat("长", 80)+"  ")
	}
	var steps []Step
	for i := 0; i < 9; i++ {
		steps = append(steps, Step{
			Label:     "步骤" + strings.Repeat("甲", 50),
			Action:    "点击" + strings.Repeat("乙", 80),
			UIState:   []string{"界面项" + strings.Repeat("丙", 80), "", "第二项"},
			Highlight: "效果" + strings.Repeat("丁", 80),
		})
	}
	raw := &Storyboard{
		Title:        "  " + longTitle + "  ",
		BeforePoints: pts,
		BeforeUI:     pts,
		AfterPoints:  pts,
		AfterUI:      pts,
		Steps:        steps,
	}
	sb, ok := NormalizeStoryboard(raw)
	if !ok || sb == nil {
		t.Fatal("expected substantive storyboard to normalize")
	}
	if got := len([]rune(sb.Title)); got != maxStoryboardTitleRunes {
		t.Fatalf("title runes = %d, want %d", got, maxStoryboardTitleRunes)
	}
	if sb.BeforeTitle != defaultBeforeTitle || sb.AfterTitle != defaultAfterTitle {
		t.Fatalf("default card titles missing: %q / %q", sb.BeforeTitle, sb.AfterTitle)
	}
	for name, list := range map[string][]string{
		"before_points": sb.BeforePoints, "before_ui": sb.BeforeUI,
		"after_points": sb.AfterPoints, "after_ui": sb.AfterUI,
	} {
		if len(list) != maxStoryboardItems {
			t.Fatalf("%s len = %d, want %d", name, len(list), maxStoryboardItems)
		}
		for _, it := range list {
			if len([]rune(it)) > maxStoryboardItemRunes {
				t.Fatalf("%s item exceeds %d runes: %q", name, maxStoryboardItemRunes, it)
			}
			if it != strings.TrimSpace(it) {
				t.Fatalf("%s item not trimmed: %q", name, it)
			}
		}
	}
	if len(sb.Steps) != maxStoryboardSteps {
		t.Fatalf("steps len = %d, want %d", len(sb.Steps), maxStoryboardSteps)
	}
	first := sb.Steps[0]
	if len([]rune(first.Label)) > maxStepLabelRunes || len([]rune(first.Action)) > maxStepActionRunes ||
		len([]rune(first.Highlight)) > maxStepHighlightRunes || len(first.UIState) != 2 {
		t.Fatalf("step bounds not enforced: %+v", first)
	}
}

func TestValidateArtifactFilename_StrictWhitelist(t *testing.T) {
	for _, good := range []string{"a.png", "A-b_1.2.gif", "x.jpg", "storyboard-before-after-01.png", "storyboard-interaction-01.mp4"} {
		if !ValidateArtifactFilename(good) {
			t.Fatalf("expected valid filename %q", good)
		}
	}
	for _, bad := range []string{
		"", ".hidden.png", "-dash.png", "_under.png", "a..png", "../a.png", "a/b.png", "a\\b.png",
		"a\x00.png", "a.svg", "a.PNG", "a.MP4", "a.png ", "a", "a.", strings.Repeat("a", 90) + ".png",
	} {
		if ValidateArtifactFilename(bad) {
			t.Fatalf("expected invalid filename %q to be rejected", bad)
		}
	}
}

func TestRenderBeforeAfterSVG_EscapesXMLAndWrapsChinese(t *testing.T) {
	evil := `"><script>alert(1)</script><x attr='y'>&`
	sb := Storyboard{
		Title:        "标题 " + evil,
		BeforeTitle:  "旧版 " + evil,
		BeforePoints: []string{"要点 " + evil},
		BeforeUI:     []string{"界面 " + evil},
		AfterTitle:   "新版 " + evil,
		AfterPoints:  []string{"新要点 " + evil},
		AfterUI:      []string{"新界面 " + evil},
	}
	svg := RenderBeforeAfterSVG(sb, `repo<&>"`, 7)
	if !strings.HasPrefix(svg, `<?xml version="1.0" encoding="UTF-8"?>`) {
		t.Fatalf("missing XML header: %s", svg[:60])
	}
	for _, forbidden := range []string{"<script", "<x attr", `attr='y'`} {
		if strings.Contains(svg, forbidden) {
			t.Fatalf("unescaped XML injection %q leaked into SVG", forbidden)
		}
	}
	for _, want := range []string{
		`width="1200" height="760"`, "Noto Sans CJK SC", "&lt;script&gt;", "&quot;", "&amp;", "&apos;",
		schematicBadgeBeforeAfter, "旧版", "新版", "repo&lt;&amp;&gt;&quot;", "PR #7",
	} {
		if !strings.Contains(svg, want) {
			t.Fatalf("before/after SVG missing %q", want)
		}
	}
	// Empty card titles fall back to the Chinese default headings at render time.
	defaultSVG := RenderBeforeAfterSVG(Storyboard{BeforePoints: []string{"旧"}, AfterPoints: []string{"新"}}, "repo", 1)
	for _, want := range []string{defaultBeforeTitle, defaultAfterTitle} {
		if !strings.Contains(defaultSVG, want) {
			t.Fatalf("before/after SVG missing default title %q", want)
		}
	}

	// Chinese wrapping never exceeds the width budget and preserves every rune.
	text := strings.Repeat("中文测试ABC", 12)
	lines := wrapSVGText(text, 20)
	if len(lines) < 2 {
		t.Fatalf("expected long text to wrap, got %v", lines)
	}
	var joined strings.Builder
	for _, line := range lines {
		units := 0
		for _, r := range line {
			units += runeUnits(r)
		}
		if units > 20 {
			t.Fatalf("wrapped line exceeds budget: %q (%d units)", line, units)
		}
		joined.WriteString(line)
	}
	if joined.String() != text {
		t.Fatalf("wrapping lost or reordered runes: %q != %q", joined.String(), text)
	}
}

func TestRenderStepFrameSVG_ClampsStepsAndEscapes(t *testing.T) {
	sb := Storyboard{
		AfterUI: []string{"<b>新按钮</b>", "状态栏"},
		Steps: []Step{
			{Label: "第一步", Action: "点击菜单", UIState: []string{"菜单展开"}, Highlight: "出现菜单"},
			{Label: "第二步", Action: "选择 <img src=x>", UIState: []string{"面板切换"}, Highlight: "内容更新"},
		},
	}
	first := RenderStepFrameSVG(sb, -9, "repo", 9)
	if !strings.Contains(first, "操作：点击菜单") || !strings.Contains(first, "变化效果：出现菜单") {
		t.Fatalf("negative step index must clamp to step 0: %s", first)
	}
	last := RenderStepFrameSVG(sb, 99, "repo", 9)
	if !strings.Contains(last, "变化效果：内容更新") || strings.Contains(last, "<img src=x>") || !strings.Contains(last, "&lt;img src=x&gt;") {
		t.Fatalf("out-of-range step index must clamp to last step with escaping: %s", last)
	}
	for _, want := range []string{`width="960" height="600"`, schematicBadgeStepFrame, "操作：", "变化效果：", "界面示意（非实机像素）"} {
		if !strings.Contains(last, want) {
			t.Fatalf("step frame missing %q", want)
		}
	}
}

func TestCollectSafeMedia_RejectsUnsafeAndCopiesValid(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	validPNG := makeTestPNG(t, 4, 4)
	validGIF := makeTestGIF(t)
	// 5.5 MiB valid ISO BMFF ftyp .mp4 (> MaxPhotoBytes 5 MiB, <= MaxGIFBytes 8 MiB) proves .mp4 uses 8 MiB animation limit.
	validMP4 := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2"), bytes.Repeat([]byte{0x00}, 5500*1024)...)
	if err := os.WriteFile(filepath.Join(src, "a.png"), validPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "b.gif"), validGIF, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "c_anim.mp4"), validMP4, 0o644); err != nil {
		t.Fatal(err)
	}
	// Unsafe/invalid entries: symlinks, directory, bad magic, truncated/bad-boxSize mp4, oversized PNG/MP4, unsupported .jpg.
	if err := os.Symlink(filepath.Join(src, "a.png"), filepath.Join(src, "link.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(src, "c_anim.mp4"), filepath.Join(src, "link.mp4")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "dir.png"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "bad.png"), []byte("NOT A PNG"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "bad_text.mp4"), []byte("PLAIN TEXT NOT AN MP4 FILE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "bad_short.mp4"), []byte("\x00\x00\x00\x18ftypis"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "bad_boxsize.mp4"), []byte("\x00\x00\x00\x04ftypisom0000"), 0o644); err != nil {
		t.Fatal(err)
	}
	oversized := append(append([]byte{}, pngMagic...), bytes.Repeat([]byte{'a'}, MaxPhotoBytes)...)
	if err := os.WriteFile(filepath.Join(src, "huge.png"), oversized, 0o644); err != nil {
		t.Fatal(err)
	}
	oversizedMP4 := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2"), bytes.Repeat([]byte{0x00}, MaxGIFBytes)...)
	if err := os.WriteFile(filepath.Join(src, "huge.mp4"), oversizedMP4, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "c.jpg"), []byte{0xFF, 0xD8, 0xFF, 0xE0}, 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-existing symlink at the destination must be replaced, never followed.
	sentinel := filepath.Join(t.TempDir(), "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("SENTINEL"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, filepath.Join(dst, "test-01.png")); err != nil {
		t.Fatal(err)
	}

	arts, err := CollectSafeMedia(src, dst, "test", "preview_cmd", "测试截图", 4)
	if err != nil {
		t.Fatalf("CollectSafeMedia: %v", err)
	}
	if len(arts) != 3 {
		t.Fatalf("expected exactly 3 valid artifacts (.png + .gif + .mp4), got %d: %+v", len(arts), arts)
	}
	for i, art := range arts {
		wantKind := "photo"
		if strings.HasSuffix(art.Filename, ".gif") || strings.HasSuffix(art.Filename, ".mp4") {
			wantKind = "animation"
		}
		if !ValidateArtifactFilename(art.Filename) || art.Source != "preview_cmd" || art.Kind != wantKind {
			t.Fatalf("artifact %d invalid metadata (want kind=%s): %+v", i, wantKind, art)
		}
		path := filepath.Join(dst, art.Filename)
		info, lerr := os.Lstat(path)
		if lerr != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("artifact %d must be a regular non-symlink file: %+v err=%v", i, info, lerr)
		}
		data, _ := os.ReadFile(path)
		sum := sha256.Sum256(data)
		if art.SHA256 != hex.EncodeToString(sum[:]) || art.Bytes != int64(len(data)) {
			t.Fatalf("artifact %d digest/size mismatch: %+v", i, art)
		}
	}
	if data, _ := os.ReadFile(sentinel); string(data) != "SENTINEL" {
		t.Fatalf("destination symlink target was overwritten: %q", string(data))
	}
	if arts[1].Filename != "test-02.gif" || !strings.Contains(arts[1].Caption, "第 2 张") {
		t.Fatalf("second artifact naming/caption mismatch: %+v", arts[1])
	}
	if arts[2].Filename != "test-03.mp4" || arts[2].Kind != "animation" || !strings.Contains(arts[2].Caption, "第 3 张") {
		t.Fatalf("third (.mp4) artifact naming/kind/caption mismatch: %+v", arts[2])
	}

	// maxFiles truncates.
	arts1, err := CollectSafeMedia(src, t.TempDir(), "cap", "storyboard", "示意图", 1)
	if err != nil || len(arts1) != 1 {
		t.Fatalf("maxFiles=1 expected 1 artifact, got %v err=%v", arts1, err)
	}
	// Missing source dir is an error.
	if _, err := CollectSafeMedia(filepath.Join(src, "nope"), dst, "x", "storyboard", "", 1); err == nil {
		t.Fatal("expected error for missing source dir")
	}

	// Oracle SF-2 ISO/IEC 14496-12 §4.2 & §4.3 FileTypeBox probes: truncated, unaligned, EOF-spanning
	// (boxSize=0), undersized (<16 for 32-bit, <24 for 64-bit largesize), or out-of-bounds ftyp headers
	// must all return false from IsValidMP4Header AND be rejected by CollectSafeMedia.
	invalidMP4Probes := []struct {
		name string
		data []byte
	}{
		{name: "boxsize_8_undersized", data: []byte("\x00\x00\x00\x08ftypisom0000")},
		{name: "boxsize_12_undersized", data: []byte("\x00\x00\x00\x0cftypisom0000")},
		{name: "boxsize_18_unaligned", data: []byte("\x00\x00\x00\x12ftypisom\x00\x00\x02\x00is")},
		{name: "boxsize_0_eof_shell", data: []byte("\x00\x00\x00\x00ftypisom\x00\x00\x02\x00isom")},
		{name: "largesize_short_16b", data: []byte("\x00\x00\x00\x01ftyp\x00\x00\x00\x00\x00\x00\x00\x00")},
		{name: "largesize_4_undersized", data: []byte("\x00\x00\x00\x01ftyp\x00\x00\x00\x00\x00\x00\x00\x04isom\x00\x00\x02\x00")},
		{name: "largesize_26_unaligned", data: []byte("\x00\x00\x00\x01ftyp\x00\x00\x00\x00\x00\x00\x00\x1aisom\x00\x00\x02\x00is")},
		{name: "largesize_28_truncated", data: []byte("\x00\x00\x00\x01ftyp\x00\x00\x00\x00\x00\x00\x00\x1cisom\x00\x00\x02\x00")},
		{name: "ftyp_truncated_24_gt_16", data: []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00")},
	}
	badMP4Dir := t.TempDir()
	for i, tc := range invalidMP4Probes {
		if IsValidMP4Header(tc.data) {
			t.Fatalf("invalid MP4 probe %s (%x) must fail IsValidMP4Header", tc.name, tc.data)
		}
		probeFile := filepath.Join(badMP4Dir, strconv.Itoa(i)+"-"+tc.name+".mp4")
		if err := os.WriteFile(probeFile, tc.data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if leaked, err := CollectSafeMedia(badMP4Dir, t.TempDir(), "badmp4", "preview_cmd", "非法动图", len(invalidMP4Probes)); err == nil || len(leaked) != 0 {
		t.Fatalf("CollectSafeMedia must reject all invalid ISO 14496-12 ftyp probes, got arts=%+v err=%v", leaked, err)
	}

	// Positive ISO 14496-12 probes: valid 32-bit ftyp (16B minimal & 20B + mdat) and valid 64-bit
	// boxSize=1 (largesize=24) ftyp must pass IsValidMP4Header and CollectSafeMedia.
	validMP4Probes := []struct {
		name string
		data []byte
	}{
		{name: "ftyp32_16b", data: []byte("\x00\x00\x00\x10ftypisom\x00\x00\x02\x00")},
		{name: "ftyp32_20b_mdat", data: []byte("\x00\x00\x00\x14ftypisom\x00\x00\x02\x00isom\x00\x00\x00\x08mdat")},
		{name: "ftyp64_largesize24", data: []byte("\x00\x00\x00\x01ftyp\x00\x00\x00\x00\x00\x00\x00\x18isom\x00\x00\x02\x00\x00\x00\x00\x08mdat")},
	}
	goodMP4Dir := t.TempDir()
	for i, tc := range validMP4Probes {
		if !IsValidMP4Header(tc.data) {
			t.Fatalf("valid MP4 probe %s (%x) must pass IsValidMP4Header", tc.name, tc.data)
		}
		if err := os.WriteFile(filepath.Join(goodMP4Dir, strconv.Itoa(i)+"-"+tc.name+".mp4"), tc.data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if goodArts, err := CollectSafeMedia(goodMP4Dir, t.TempDir(), "goodmp4", "preview_cmd", "合法动图", len(validMP4Probes)); err != nil || len(goodArts) != len(validMP4Probes) {
		t.Fatalf("CollectSafeMedia expected %d valid 32/64-bit MP4 artifacts, got %+v err=%v", len(validMP4Probes), goodArts, err)
	}
}

func TestExtractAuthorMediaURLs_WhitelistDedupMax2(t *testing.T) {
	body := strings.Join([]string{
		"截图：![alt](https://user-images.githubusercontent.com/1/aaa.png)",
		"<img src='https://private-user-images.githubusercontent.com/2/bbb.gif?x=1&amp;y=2'>",
		"https://github.com/user-attachments/assets/cccc-dddd",
		"[raw](https://raw.githubusercontent.com/org/repo/main/pic.png)",
		"[链接图1](https://user-images.githubusercontent.com/1/link1.jpeg)",
		"[链接图2](https://user-images.githubusercontent.com/1/link2.gif)",
		"[超出6上限](https://user-images.githubusercontent.com/1/overflow7.png)",
		"![dup](https://user-images.githubusercontent.com/1/aaa.png)",
		"![evil](https://evil.example/steal.png)",
		"![http](http://user-images.githubusercontent.com/1/plain.png)",
		"![badpath](https://github.com/other/repo/raw/main/x.png)",
		"<img src=\"https://raw.githubusercontent.com/\">",
	}, "\n")
	urls := ExtractAuthorMediaURLs(body)
	if len(urls) != 6 {
		t.Fatalf("expected max 6 whitelisted candidate URLs, got %d: %v", len(urls), urls)
	}
	for _, u := range urls {
		if !strings.HasPrefix(u, "https://") {
			t.Fatalf("non-https URL leaked: %q", u)
		}
		if strings.Contains(u, "evil.example") || strings.Contains(u, "other/repo") {
			t.Fatalf("non-whitelisted URL leaked: %q", u)
		}
	}
	if !strings.Contains(urls[1], "&y=2") {
		t.Fatalf("HTML entity should be unescaped, got %q", urls[1])
	}
	if got := ExtractAuthorMediaURLs(""); len(got) != 0 {
		t.Fatalf("empty PR body must yield no URLs, got %v", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func respWith(status int, body []byte, location string) *http.Response {
	h := make(http.Header)
	if location != "" {
		h.Set("Location", location)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func stubAuthorMediaResolver(t *testing.T) {
	t.Helper()
	orig := lookupAuthorMediaIPs
	lookupAuthorMediaIPs = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "loopback.githubusercontent.com":
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		case "private.githubusercontent.com":
			return []net.IPAddr{{IP: net.ParseIP("10.1.2.3")}}, nil
		default:
			return []net.IPAddr{{IP: net.ParseIP("140.82.112.3")}}, nil
		}
	}
	t.Cleanup(func() { lookupAuthorMediaIPs = orig })
}

func TestFetchAuthorMedia_DownloadsValidAndStripsCredentials(t *testing.T) {
	stubAuthorMediaResolver(t)
	pngBytes := makeTestPNG(t, 2, 2)
	gifBytes := makeTestGIF(t)
	var seen []*http.Request
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Clone(context.Background()))
		if strings.HasSuffix(r.URL.Path, ".gif") {
			return respWith(http.StatusOK, gifBytes, ""), nil
		}
		return respWith(http.StatusOK, pngBytes, ""), nil
	})}
	dst := t.TempDir()
	arts, err := FetchAuthorMedia(context.Background(), client, []string{
		"https://user-images.githubusercontent.com/1/a.png",
		"https://private-user-images.githubusercontent.com/2/b.gif",
	}, dst, 42)
	if err != nil {
		t.Fatalf("FetchAuthorMedia: %v", err)
	}
	if len(arts) != 2 {
		t.Fatalf("expected 2 artifacts, got %d: %+v", len(arts), arts)
	}
	if arts[0].Kind != "photo" || arts[0].Filename != "author-01.png" || arts[0].Source != "author" ||
		!strings.Contains(arts[0].Caption, "PR #42") {
		t.Fatalf("unexpected photo artifact: %+v", arts[0])
	}
	if arts[1].Kind != "animation" || arts[1].Filename != "author-02.gif" {
		t.Fatalf("unexpected animation artifact: %+v", arts[1])
	}
	for _, r := range seen {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Fatalf("author media request must never carry credentials: %v", r.Header)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "author-01.png")); err != nil {
		t.Fatalf("saved PNG missing: %v", err)
	}
}

func TestFetchAuthorMedia_RedirectPolicyRejectsAndStrips(t *testing.T) {
	stubAuthorMediaResolver(t)
	pngBytes := makeTestPNG(t, 2, 2)

	// 1. Whitelisted redirect to AWS S3 asset host succeeds and strips Authorization.
	var hops int
	var secondAuth string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hops++
		if hops == 1 {
			return respWith(http.StatusFound, nil, "https://github-production-user-asset-6210df.s3.amazonaws.com/asset.png"), nil
		}
		secondAuth = r.Header.Get("Authorization")
		return respWith(http.StatusOK, pngBytes, ""), nil
	})}
	arts, err := FetchAuthorMedia(context.Background(), client,
		[]string{"https://user-images.githubusercontent.com/1/a.png"}, t.TempDir(), 1)
	if err != nil || len(arts) != 1 {
		t.Fatalf("whitelisted redirect should succeed: arts=%+v err=%v", arts, err)
	}
	if hops != 2 || secondAuth != "" {
		t.Fatalf("expected 2 hops with no auth header, hops=%d auth=%q", hops, secondAuth)
	}

	// 2. Non-whitelisted initial host, non-HTTPS, and loopback/private IPs are rejected before any HTTP.
	for _, bad := range []string{
		"https://evil.example/a.png",
		"http://user-images.githubusercontent.com/1/a.png",
		"https://loopback.githubusercontent.com/1/a.png",
		"https://private.githubusercontent.com/1/a.png",
		"https://github.com/other/repo/a.png",
	} {
		calls := 0
		guard := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return respWith(http.StatusOK, pngBytes, ""), nil
		})}
		if _, err := FetchAuthorMedia(context.Background(), guard, []string{bad}, t.TempDir(), 1); err == nil {
			t.Fatalf("expected rejection for %q", bad)
		}
		if calls != 0 {
			t.Fatalf("rejected URL %q must not trigger HTTP calls, got %d", bad, calls)
		}
	}

	// 3. Redirect to non-HTTPS or non-whitelisted host is rejected.
	for _, loc := range []string{
		"http://user-images.githubusercontent.com/1/b.png",
		"https://evil.example/b.png",
	} {
		calls := 0
		redir := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return respWith(http.StatusFound, nil, loc), nil
		})}
		if _, err := FetchAuthorMedia(context.Background(), redir,
			[]string{"https://user-images.githubusercontent.com/1/a.png"}, t.TempDir(), 1); err == nil {
			t.Fatalf("redirect to %q must be rejected", loc)
		}
		if calls != 1 {
			t.Fatalf("redirect to %q should stop before second hop, calls=%d", loc, calls)
		}
	}

	// 4. More than 3 redirect hops is rejected.
	hopCalls := 0
	chain := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hopCalls++
		return respWith(http.StatusFound, nil, "https://user-images.githubusercontent.com/1/next.png"), nil
	})}
	if _, err := FetchAuthorMedia(context.Background(), chain,
		[]string{"https://user-images.githubusercontent.com/1/a.png"}, t.TempDir(), 1); err == nil {
		t.Fatal("redirect chain longer than 3 hops must be rejected")
	}
	if hopCalls > 4 {
		t.Fatalf("expected redirect cap to stop at 4 requests, got %d", hopCalls)
	}

	// 5. Non-image magic is rejected.
	badMagic := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return respWith(http.StatusOK, []byte("plain text not an image"), ""), nil
	})}
	if _, err := FetchAuthorMedia(context.Background(), badMagic,
		[]string{"https://user-images.githubusercontent.com/1/a.png"}, t.TempDir(), 1); err == nil {
		t.Fatal("non-image magic must be rejected")
	}

	// 6. HTTP error status is rejected.
	statusErr := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return respWith(http.StatusNotFound, pngBytes, ""), nil
	})}
	if _, err := FetchAuthorMedia(context.Background(), statusErr,
		[]string{"https://user-images.githubusercontent.com/1/a.png"}, t.TempDir(), 1); err == nil {
		t.Fatal("non-200 response must be rejected")
	}
}

func TestRenderStoryboardMedia_ErrorPathsAndNoSVGNoop(t *testing.T) {
	if _, err := RenderStoryboardMedia(context.Background(), nil, Storyboard{BeforePoints: []string{"x"}}, t.TempDir(), "repo", 1); err == nil {
		t.Fatal("nil runner must error")
	}
	runner := sandbox.NewRunner(config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true})
	if _, err := RenderStoryboardMedia(context.Background(), runner, Storyboard{Title: "空"}, t.TempDir(), "repo", 1); err == nil {
		t.Fatal("empty storyboard must error")
	}
	if arts, err := RenderChangedSVGs(context.Background(), runner, "", "", nil, "", "head", []string{"docs/a.md", "../escape.svg", "/abs.svg"}, t.TempDir()); err != nil || len(arts) != 0 {
		t.Fatalf("non-svg/traversal paths must be a no-op, got arts=%v err=%v", arts, err)
	}
}

func TestRenderVisuals_RealSandboxSmoke(t *testing.T) {
	if os.Getenv("NIGHTWATCH_REAL_SANDBOX_SMOKE") != "1" {
		t.Skip("set NIGHTWATCH_REAL_SANDBOX_SMOKE=1 to run real bwrap + rsvg-convert + ffmpeg visual smoke")
	}
	runner := sandbox.NewRunner(config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, TmpfsSizeMB: 512})
	sb := Storyboard{
		Title:        "新增深色主题切换按钮",
		BeforeTitle:  "改前（当前版本）",
		BeforePoints: []string{"顶部导航只有浅色模式", "设置页没有主题选项"},
		BeforeUI:     []string{"导航栏：首页 / 文档", "背景：浅色"},
		AfterTitle:   "改后（本次改动）",
		AfterPoints:  []string{"顶部导航新增月亮图标按钮", "点击后立即切换深色主题"},
		AfterUI:      []string{"导航栏：首页 / 文档 / 🌙", "背景：深色"},
		Steps: []Step{
			{Label: "打开页面", Action: "打开首页并观察顶部导航", UIState: []string{"右上角出现月亮按钮"}, Highlight: "新增主题切换入口"},
			{Label: "点击按钮", Action: "点击右上角月亮按钮", UIState: []string{"按钮高亮，背景变为深色"}, Highlight: "整页切换到深色主题"},
			{Label: "刷新页面", Action: "刷新浏览器页面", UIState: []string{"深色主题保持生效"}, Highlight: "主题选择被持久化"},
		},
	}
	dst := t.TempDir()
	arts, err := RenderStoryboardMedia(context.Background(), runner, sb, dst, "demo-repo", 88)
	if err != nil {
		t.Fatalf("RenderStoryboardMedia real smoke failed: %v", err)
	}
	if len(arts) != 2 {
		t.Fatalf("expected PNG + MP4 animation artifacts, got %d: %+v", len(arts), arts)
	}
	if arts[0].Kind != "photo" || arts[1].Kind != "animation" || arts[0].Source != "storyboard" || arts[1].Source != "storyboard" {
		t.Fatalf("unexpected artifact kinds/sources: %+v", arts)
	}
	if arts[1].Filename != "storyboard-interaction-01.mp4" {
		t.Fatalf("expected Telegram-native MP4 animation filename storyboard-interaction-01.mp4, got %q", arts[1].Filename)
	}
	pngPath := filepath.Join(dst, arts[0].Filename)
	pngFile, err := os.Open(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(pngFile)
	_ = pngFile.Close()
	if err != nil {
		t.Fatalf("before/after PNG is not decodable: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 1200 || b.Dy() != 760 {
		t.Fatalf("before/after PNG size = %dx%d, want 1200x760", b.Dx(), b.Dy())
	}
	mp4Path := filepath.Join(dst, arts[1].Filename)
	mp4Bytes, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatal(err)
	}
	if !IsValidMP4Header(mp4Bytes) {
		t.Fatalf("rendered MP4 failed ISO 14496-12 ftyp header validation (len=%d, boxSize=%d)",
			len(mp4Bytes), binary.BigEndian.Uint32(mp4Bytes[:min(len(mp4Bytes), 4)]))
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("ffprobe required for NIGHTWATCH_REAL_SANDBOX_SMOKE=1 MP4 stream validation: %v", err)
	}
	ffprobeJSON, err := exec.Command(ffprobePath, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", mp4Path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe failed on %s: %v\n%s", mp4Path, err, string(ffprobeJSON))
	}
	var probe struct {
		Streams []struct {
			CodecType    string `json:"codec_type"`
			CodecName    string `json:"codec_name"`
			PixFmt       string `json:"pix_fmt"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			RFrameRate   string `json:"r_frame_rate"`
			AvgFrameRate string `json:"avg_frame_rate"`
			Duration     string `json:"duration"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(ffprobeJSON, &probe); err != nil {
		t.Fatalf("unmarshal ffprobe JSON: %v\n%s", err, string(ffprobeJSON))
	}
	videoCount, audioCount := 0, 0
	var videoDurStr string
	for _, s := range probe.Streams {
		switch s.CodecType {
		case "audio":
			audioCount++
		case "video":
			videoCount++
			if s.CodecName != "h264" || s.PixFmt != "yuv420p" {
				t.Fatalf("MP4 video stream codec/pix_fmt = %s/%s, want h264/yuv420p", s.CodecName, s.PixFmt)
			}
			if s.Width != 960 || s.Height != 600 || s.Width%2 != 0 || s.Height%2 != 0 {
				t.Fatalf("MP4 video dimensions = %dx%d, want even 960x600", s.Width, s.Height)
			}
			if s.RFrameRate != "12/1" || s.AvgFrameRate != "12/1" {
				t.Fatalf("MP4 frame rate r=%q avg=%q, want 12/1 CFR", s.RFrameRate, s.AvgFrameRate)
			}
			videoDurStr = s.Duration
		}
	}
	if audioCount != 0 || videoCount != 1 {
		t.Fatalf("MP4 streams video=%d audio=%d, want 1 silent video stream and 0 audio streams", videoCount, audioCount)
	}
	if strings.TrimSpace(videoDurStr) == "" {
		videoDurStr = probe.Format.Duration
	}
	durSec, err := strconv.ParseFloat(strings.TrimSpace(videoDurStr), 64)
	if err != nil || durSec <= 5.0 {
		t.Fatalf("MP4 duration = %q (%.3fs, err=%v), want > 5.0s", videoDurStr, durSec, err)
	}

	// Verify Chinese rendering inside the sandbox emits no Fontconfig errors.
	st, cleanup, err := runner.PrepareToolStage(nil, sandbox.StageOptions{NoTools: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	svg := RenderStepFrameSVG(sb, 0, "demo-repo", 88)
	if err := os.WriteFile(filepath.Join(st.Work, "probe.svg"), []byte(svg), 0o644); err != nil {
		t.Fatal(err)
	}
	rsvgPath, err := sandboxVisibleTool("rsvg-convert")
	if err != nil {
		t.Fatal(err)
	}
	res, probeOut, err := runner.ExecWithOutputDir(context.Background(), st, "/work",
		[]string{rsvgPath, "-w", "960", "-f", "png", "/work/probe.svg", "-o", "/tmp/nw-preview/probe.png"}, nil, 60*time.Second)
	if probeOut != "" {
		defer os.RemoveAll(probeOut)
	}
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("probe render failed: exit=%d err=%v out=%s", res.ExitCode, err, res.Stdout)
	}
	if strings.Contains(strings.ToLower(res.Stdout), "fontconfig error") {
		t.Fatalf("Fontconfig error leaked during CJK render: %s", res.Stdout)
	}

	// Real SVG icon diff rendering.
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = repoDir
		out, gerr := cmd.CombinedOutput()
		if gerr != nil {
			t.Fatalf("git %v: %v\n%s", args, gerr, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Visual Test")
	runGit("config", "user.email", "visual@example.com")
	baseSVG := `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64"><circle cx="32" cy="32" r="24" fill="#ef4444"/></svg>`
	headSVG := `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64"><rect x="8" y="8" width="48" height="48" rx="10" fill="#22c55e"/></svg>`
	if err := os.WriteFile(filepath.Join(repoDir, "icon.svg"), []byte(baseSVG), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "icon.svg")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repoDir, "icon.svg"), []byte(headSVG), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "icon.svg")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")
	svgDst := t.TempDir()
	iconArts, err := RenderChangedSVGs(context.Background(), runner, repoDir, repoDir, os.Environ(), baseSHA, headSHA, []string{"icon.svg"}, svgDst)
	if err != nil || len(iconArts) != 1 {
		t.Fatalf("RenderChangedSVGs real smoke failed: arts=%+v err=%v", iconArts, err)
	}
	if iconArts[0].Source != "svg_diff" || !strings.Contains(iconArts[0].Caption, "icon.svg") || !strings.Contains(iconArts[0].Caption, "改前 vs 改后") {
		t.Fatalf("unexpected svg_diff artifact: %+v", iconArts[0])
	}
	f, err := os.Open(filepath.Join(svgDst, iconArts[0].Filename))
	if err != nil {
		t.Fatal(err)
	}
	composed, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		t.Fatalf("composed icon diff PNG invalid: %v", err)
	}
	if composed.Bounds().Dx() <= 256 || composed.Bounds().Dy() <= 256 {
		t.Fatalf("composed icon diff too small: %v", composed.Bounds())
	}
}

func TestRunPreviewCmd_GIFKindBoundedScanAndSandboxQuota(t *testing.T) {
	cfg := config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, TmpfsSizeMB: 128}
	if err := sandbox.CheckAvailability(cfg); err != nil {
		t.Skipf("real bwrap unavailable: %v", err)
	}
	runner := sandbox.NewRunner(cfg)
	st, cleanup, err := runner.PrepareToolStage(nil, sandbox.StageOptions{NoTools: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	gifBytes := makeTestGIF(t)
	if err := os.WriteFile(filepath.Join(st.Work, "seed.gif"), gifBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// Verify NIGHTWATCH_PREVIEW_DIR=/tmp/nw-preview (inside sandbox tmpfs, never /out),
	// create 5,000 decoy files to exercise bounded scanning, and emit one valid .gif.
	previewCmd := `
set -e
[ "$NIGHTWATCH_PREVIEW_DIR" = "/tmp/nw-preview" ]
[ ! -e /out ]
cp /work/seed.gif "$NIGHTWATCH_PREVIEW_DIR/0001-demo.gif"
i=1
while [ "$i" -le 5000 ]; do
  : > "$NIGHTWATCH_PREVIEW_DIR/noise-$i.txt"
  i=$((i + 1))
done
`
	dst := t.TempDir()
	arts, err := RunPreviewCmd(context.Background(), runner, st, previewCmd, dst, "demo-repo", 19)
	if err != nil {
		t.Fatalf("RunPreviewCmd failed: %v", err)
	}
	if len(arts) != 1 || arts[0].Kind != "animation" || arts[0].Filename != "preview-01.gif" {
		t.Fatalf("RunPreviewCmd .gif must have Kind=animation, got %+v", arts)
	}
	// Host stage directory must not retain temporary out-* directories after RunPreviewCmd returns.
	stageEntries, err := os.ReadDir(st.Root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range stageEntries {
		if strings.HasPrefix(e.Name(), "out-") {
			t.Fatalf("RunPreviewCmd leaked host output dir %s in stage root", e.Name())
		}
	}
	// Oversized single-file write (>16 MiB) inside preview_cmd must be stopped by ulimit -f 16384.
	oversizeCmd := `dd if=/dev/zero of="$NIGHTWATCH_PREVIEW_DIR/bomb.png" bs=1048576 count=20`
	if _, err := RunPreviewCmd(context.Background(), runner, st, oversizeCmd, t.TempDir(), "demo-repo", 20); err == nil {
		t.Fatal("oversized 20 MiB write inside preview_cmd must fail under ulimit -f 16384")
	}
}

func TestAuthorMedia_StripCodeAndCommentsPathTraversalIPGuardsAndCandidateFallback(t *testing.T) {
	body := strings.Join([]string{
		"<!-- ![comment-fake](https://user-images.githubusercontent.com/1/comment-fake.png) -->",
		"```markdown",
		"![fenced-fake](https://user-images.githubusercontent.com/1/fenced-fake.png)",
		"```",
		"~~~html",
		"<img src=\"https://user-images.githubusercontent.com/1/tilde-fake.png\">",
		"~~~",
		"[非图片链接](https://github.com/user-attachments/assets/not-an-image-zip)",
		"[非图片raw](https://raw.githubusercontent.com/org/repo/main/README.md)",
		"![raw非图片](https://raw.githubusercontent.com/org/repo/main/config.toml)",
		"![路径穿越](https://github.com/user-attachments/assets/../../org/repo/raw/main/evil.png)",
		"![反斜杠穿越](https://user-images.githubusercontent.com/1/..\\evil.png)",
		"![broken1](https://user-images.githubusercontent.com/1/broken1.png)",
		"![broken2](https://user-images.githubusercontent.com/1/broken2.png)",
		"[普通图片链接](https://user-images.githubusercontent.com/1/real1.JPG)",
		"![raw真图片](https://raw.githubusercontent.com/org/repo/main/real2.png)",
		"<!-- unclosed comment at bottom ![unclosed-fake](https://user-images.githubusercontent.com/1/unclosed-fake.png)",
	}, "\n")

	urls := ExtractAuthorMediaURLs(body)
	if len(urls) != 4 {
		t.Fatalf("expected 4 sanitized candidate URLs (2 broken + 2 real), got %d: %v", len(urls), urls)
	}
	for _, u := range urls {
		for _, forbidden := range []string{"fake", "not-an-image", "README", "config.toml", "evil"} {
			if strings.Contains(u, forbidden) {
				t.Fatalf("unsanitized URL %q leaked into candidates %v", u, urls)
			}
		}
	}

	// FetchAuthorMedia skips the first 2 broken URLs (404) and still collects the 2 valid screenshots.
	origLookup := lookupAuthorMediaIPs
	t.Cleanup(func() { lookupAuthorMediaIPs = origLookup })
	stubAuthorMediaResolver(t)

	pngBytes := makeTestPNG(t, 2, 2)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "broken") {
			return respWith(http.StatusNotFound, []byte("missing"), ""), nil
		}
		return respWith(http.StatusOK, pngBytes, ""), nil
	})}
	arts, err := FetchAuthorMedia(context.Background(), client, urls, t.TempDir(), 55)
	if len(arts) != 2 {
		t.Fatalf("expected 2 valid author screenshots after skipping 2 broken links, got %d (%+v) err=%v", len(arts), arts, err)
	}

	// CGNAT 100.64.0.0/10, 0.0.0.0/8, and direct Fake-IP 198.18.0.0/15 must all be blocked.
	for _, blockedIP := range []string{"100.64.0.1", "100.127.255.254", "0.1.2.3", "198.18.0.25", "198.19.1.1"} {
		if !isBlockedMediaIP(net.ParseIP(blockedIP)) {
			t.Fatalf("expected %s to be blocked by isBlockedMediaIP", blockedIP)
		}
	}

	// CookieJar on caller's http.Client must be cleared (clone.Jar = nil) so ambient cookies never leak.
	jar, _ := cookiejar.New(nil)
	targetU, _ := url.Parse("https://user-images.githubusercontent.com/1/real1.JPG")
	jar.SetCookies(targetU, []*http.Cookie{{Name: "gh_sess", Value: "ambient-cookie"}})
	var leakedCookie string
	jarClient := &http.Client{
		Jar: jar,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			leakedCookie = r.Header.Get("Cookie")
			return respWith(http.StatusOK, pngBytes, ""), nil
		}),
	}
	if _, err := FetchAuthorMedia(context.Background(), jarClient, []string{targetU.String()}, t.TempDir(), 56); err != nil {
		t.Fatalf("FetchAuthorMedia with CookieJar client failed: %v", err)
	}
	if leakedCookie != "" {
		t.Fatalf("clone.Jar=nil must prevent CookieJar leakage, got Cookie=%q", leakedCookie)
	}

	// Direct-connection dial-time DNS Rebinding TOCTOU: lookup #1 returns public IP, lookup #2
	// rebinds to 127.0.0.1 during DialContext -> must abort before opening any TCP socket!
	rebindTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("DNS rebinding reached local loopback server!")
		_, _ = w.Write(pngBytes)
	}))
	defer rebindTarget.Close()
	lookups := 0
	lookupAuthorMediaIPs = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		lookups++
		if lookups == 1 {
			return []net.IPAddr{{IP: net.ParseIP("140.82.112.3")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	directClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   3 * time.Second,
	}
	if _, err := FetchAuthorMedia(context.Background(), directClient,
		[]string{"https://user-images.githubusercontent.com/1/rebind.png"}, t.TempDir(), 57); err == nil {
		t.Fatal("DNS rebinding to 127.0.0.1 on direct connection must be blocked at dial time")
	}
	if lookups < 2 {
		t.Fatalf("expected both pre-check and dial-time DNS resolution on direct transport, lookups=%d", lookups)
	}

	// Fake-IP 198.18.0.25: rejected on direct transport, permitted ONLY when routed via an explicit proxy
	// to an allowlisted public HTTPS GitHub domain (while 127.0.0.1/100.64.0.1 remain blocked even via proxy).
	lookupAuthorMediaIPs = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "cgnat.githubusercontent.com" {
			return []net.IPAddr{{IP: net.ParseIP("100.64.0.9")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("198.18.0.25")}}, nil
	}
	if _, err := FetchAuthorMedia(context.Background(), directClient,
		[]string{"https://user-images.githubusercontent.com/1/fakeip.png"}, t.TempDir(), 58); err == nil {
		t.Fatal("Fake-IP 198.18.0.25 must be rejected on direct transport without explicit proxy")
	}

	tlsOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pngBytes)
	}))
	defer tlsOrigin.Close()
	connectProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "want CONNECT", http.StatusMethodNotAllowed)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijacker", http.StatusInternalServerError)
			return
		}
		clientConn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = buf.Flush()
		upConn, err := net.Dial("tcp", tlsOrigin.Listener.Addr().String())
		if err != nil {
			_ = clientConn.Close()
			return
		}
		go func() {
			_, _ = io.Copy(upConn, clientConn)
			_ = upConn.Close()
		}()
		_, _ = io.Copy(clientConn, upConn)
		_ = clientConn.Close()
	}))
	defer connectProxy.Close()
	proxyU, _ := url.Parse(connectProxy.URL)
	proxiedClient := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyU),
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		Timeout: 5 * time.Second,
	}
	proxiedArts, err := FetchAuthorMedia(context.Background(), proxiedClient,
		[]string{"https://user-images.githubusercontent.com/1/proxied.png"}, t.TempDir(), 59)
	if err != nil || len(proxiedArts) != 1 {
		t.Fatalf("explicit proxy with host Fake-IP 198.18.0.25 should succeed: arts=%+v err=%v", proxiedArts, err)
	}
	if _, err := FetchAuthorMedia(context.Background(), proxiedClient,
		[]string{"https://cgnat.githubusercontent.com/1/blocked.png"}, t.TempDir(), 60); err == nil {
		t.Fatal("CGNAT 100.64.0.9 must still be rejected even when an explicit proxy is configured")
	}
}

package visual

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/dorokuma/nightwatch/internal/sandbox"
)

const (
	// MaxPhotoBytes is the unified 5 MiB ceiling for PNG and JPEG visual artifacts.
	MaxPhotoBytes = 5 << 20
	// MaxGIFBytes is the unified 8 MiB ceiling for GIF and MP4 animation artifacts.
	MaxGIFBytes = 8 << 20
	// MaxAnimationBytes aliases MaxGIFBytes for silent MP4 and GIF animation artifacts.
	MaxAnimationBytes = MaxGIFBytes

	maxCollectDirScanEntries = 64
	maxStoryboardArtifacts   = 4
	maxSVGDiffFiles          = 3
	maxSVGSourceBytes        = 512 << 10
)

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// ValidateArtifactFilename enforces a strict whitelist: it must start with an alphanumeric,
// contain only [a-zA-Z0-9._-], contain no traversal sequence, and end with png/gif/jpg/mp4.
func ValidateArtifactFilename(name string) bool {
	if name == "" || len(name) > 85 {
		return false
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	first := name[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')) {
		return false
	}
	lower := name
	if !strings.HasSuffix(lower, ".png") && !strings.HasSuffix(lower, ".gif") &&
		!strings.HasSuffix(lower, ".jpg") && !strings.HasSuffix(lower, ".mp4") {
		return false
	}
	dot := strings.LastIndex(lower, ".")
	if dot <= 0 {
		return false
	}
	stem := name[:dot]
	for i := 0; i < len(stem); i++ {
		c := stem[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func sanitizeArtifactPrefix(prefix string) string {
	var b strings.Builder
	for _, r := range prefix {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "visual"
	}
	if c := out[0]; !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
		out = "v" + out
	}
	if len(out) > 60 {
		out = out[:60]
	}
	return out
}

// CollectSafeMedia validates and copies regular .png/.gif/.mp4 files from srcDir into dstDir with
// bounded directory scanning (at most 64 directory entries), symlink/special-file rejection,
// magic-number verification, size limits, O_NOFOLLOW reads, atomic writes, and SHA-256 digests.
func CollectSafeMedia(srcDir, dstDir, prefix, source, captionPrefix string, maxFiles int) ([]Artifact, error) {
	if maxFiles <= 0 {
		maxFiles = 4
	}
	dirFile, err := os.Open(srcDir)
	if err != nil {
		return nil, fmt.Errorf("读取视觉产物目录失败: %w", err)
	}
	entries, err := dirFile.ReadDir(maxCollectDirScanEntries)
	_ = dirFile.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("读取视觉产物目录失败: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建视觉产物目录失败: %w", err)
	}
	prefix = sanitizeArtifactPrefix(prefix)
	var out []Artifact
	for _, entry := range entries {
		if len(out) >= maxFiles {
			break
		}
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".png" && ext != ".gif" && ext != ".mp4" {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		info, lerr := os.Lstat(srcPath)
		if lerr != nil || !info.Mode().IsRegular() {
			continue
		}
		limit := int64(MaxPhotoBytes)
		kind := "photo"
		if ext == ".gif" || ext == ".mp4" {
			limit = MaxGIFBytes
			kind = "animation"
		}
		if info.Size() <= 0 || info.Size() > limit {
			continue
		}
		data, rerr := readNoFollowBounded(srcPath, limit)
		if rerr != nil {
			continue
		}
		if !mediaMagicMatches(data, ext) {
			continue
		}
		outName := fmt.Sprintf("%s-%02d%s", prefix, len(out)+1, ext)
		if !ValidateArtifactFilename(outName) {
			continue
		}
		if _, werr := writeArtifactAtomic(dstDir, outName, data); werr != nil {
			continue
		}
		caption := strings.TrimSpace(captionPrefix)
		if caption == "" {
			caption = "可视化预览"
		}
		if len(out) > 0 {
			caption = fmt.Sprintf("%s（第 %d 张）", caption, len(out)+1)
		}
		sum := sha256.Sum256(data)
		out = append(out, Artifact{
			Kind:     kind,
			Filename: outName,
			Caption:  caption,
			Source:   source,
			SHA256:   hex.EncodeToString(sum[:]),
			Bytes:    int64(len(data)),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("未在输出目录中找到合法的图片或动图")
	}
	return out, nil
}

// IsValidMP4Header verifies an ISO/IEC 14496-12 FileTypeBox ("ftyp") at offset 0:
//   - standard 32-bit box: size >= 16 (8-byte header + major_brand + minor_version), 4-byte aligned, and len(data) >= size;
//   - 64-bit largesize box (size == 1): largesize >= 24 (16-byte extended header + major_brand + minor_version), 4-byte aligned, and len(data) >= largesize;
//   - size == 0 at offset 0 is rejected because an EOF-spanning ftyp leaves no room for moov/mdat boxes.
func IsValidMP4Header(data []byte) bool {
	if len(data) < 16 || !bytes.Equal(data[4:8], []byte("ftyp")) {
		return false
	}
	switch boxSize := binary.BigEndian.Uint32(data[0:4]); boxSize {
	case 0:
		return false
	case 1:
		if len(data) < 24 {
			return false
		}
		largeSize := binary.BigEndian.Uint64(data[8:16])
		return largeSize >= 24 && largeSize%4 == 0 && uint64(len(data)) >= largeSize
	default:
		return boxSize >= 16 && boxSize%4 == 0 && uint64(len(data)) >= uint64(boxSize)
	}
}

func mediaMagicMatches(data []byte, ext string) bool {
	switch ext {
	case ".png":
		return len(data) >= len(pngMagic) && bytes.Equal(data[:len(pngMagic)], pngMagic)
	case ".gif":
		return len(data) >= 6 && (bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")))
	case ".jpg":
		return len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF
	case ".mp4":
		return IsValidMP4Header(data)
	default:
		return false
	}
}

func readNoFollowBounded(path string, limit int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() <= 0 || info.Size() > limit {
		return nil, errors.New("file size out of bounds")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}

func writeArtifactAtomic(dstDir, name string, data []byte) (string, error) {
	if !ValidateArtifactFilename(name) {
		return "", fmt.Errorf("非法的视觉产物文件名 %q", name)
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dstDir, ".nw-visual-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	finalPath := filepath.Join(dstDir, name)
	if err := os.Rename(tmpName, finalPath); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return finalPath, nil
}

// sandboxVisibleTool resolves a host tool path and verifies it lives under a directory that
// the hardened bwrap sandbox mounts read-only (/usr/bin, /usr/sbin, /bin, /sbin).
func sandboxVisibleTool(name string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("宿主机缺少 %s", name)
	}
	if resolved, rerr := filepath.EvalSymlinks(p); rerr == nil {
		p = resolved
	}
	clean := filepath.Clean(p)
	for _, prefix := range []string{"/usr/bin/", "/usr/sbin/", "/bin/", "/sbin/"} {
		if strings.HasPrefix(clean, prefix) {
			return clean, nil
		}
	}
	return "", fmt.Errorf("%s 路径 %q 不在沙箱只读挂载目录内", name, clean)
}

// RenderStoryboardMedia renders the normalized storyboard into a before/after PNG and (when
// there are >= 2 steps) a Telegram-native silent H.264 yuv420p 12 fps CFR +faststart looping MP4
// (automatically falling back to a 10 fps CFR looping GIF if libx264 is unavailable) inside the
// offline unprivileged bwrap sandbox. Any tool/render failure returns a descriptive error (plus
// any already-collected artifacts) so callers can degrade gracefully without blocking the audit.
func RenderStoryboardMedia(ctx context.Context, sbRunner *sandbox.Runner, sb Storyboard, dstDir, repoName string, prNumber int) ([]Artifact, error) {
	if sbRunner == nil {
		return nil, errors.New("沙箱运行器为空")
	}
	normalized, ok := NormalizeStoryboard(&sb)
	if !ok {
		return nil, errors.New("分镜缺少可渲染内容")
	}
	rsvgPath, err := sandboxVisibleTool("rsvg-convert")
	if err != nil {
		return nil, err
	}
	st, cleanup, err := sbRunner.PrepareToolStage(nil, sandbox.StageOptions{NoTools: true})
	if err != nil {
		return nil, fmt.Errorf("准备视觉渲染沙箱失败: %w", err)
	}
	defer cleanup()

	beforeAfterSVG := RenderBeforeAfterSVG(*normalized, repoName, prNumber)
	if err := os.WriteFile(filepath.Join(st.Work, "before-after.svg"), []byte(beforeAfterSVG), 0o644); err != nil {
		return nil, fmt.Errorf("写入示意图 SVG 失败: %w", err)
	}
	res, outDir, err := sbRunner.ExecWithOutputDir(ctx, st, "/work",
		[]string{rsvgPath, "-w", "1200", "-f", "png", "/work/before-after.svg", "-o", "/tmp/nw-preview/before-after.png"},
		nil, 90*time.Second)
	if outDir != "" {
		defer os.RemoveAll(outDir)
	}
	if err != nil {
		return nil, fmt.Errorf("渲染对比大图失败: %w", err)
	}
	if res.ExitCode != 0 || res.TimedOut {
		return nil, fmt.Errorf("渲染对比大图失败（退出码 %d）：%s", res.ExitCode, tailText(res.Stdout, 400))
	}
	artifacts, err := CollectSafeMedia(outDir, dstDir, "storyboard-before-after", "storyboard",
		"交互示意图：改前 vs 改后（依据代码生成，非实机像素）", 1)
	_ = os.RemoveAll(outDir)
	if err != nil {
		return nil, err
	}

	if len(normalized.Steps) < 2 {
		return artifacts, nil
	}
	ffmpegPath, ffErr := sandboxVisibleTool("ffmpeg")
	if ffErr != nil {
		return artifacts, ffErr
	}
	frameCount := len(normalized.Steps)
	for i := 0; i < frameCount; i++ {
		frameSVG := RenderStepFrameSVG(*normalized, i, repoName, prNumber)
		name := fmt.Sprintf("frame-%02d.svg", i+1)
		if err := os.WriteFile(filepath.Join(st.Work, name), []byte(frameSVG), 0o644); err != nil {
			return artifacts, fmt.Errorf("写入动画帧 SVG 失败: %w", err)
		}
	}
	var script strings.Builder
	script.WriteString("set -e\n")
	for i := 1; i <= frameCount; i++ {
		fmt.Fprintf(&script, "%s -w 960 -f png /work/frame-%02d.svg -o /tmp/frame-%02d.png\n", rsvgPath, i, i)
	}
	fmt.Fprintf(&script, "if ! %s -y -loglevel error -framerate 0.45 -i /tmp/frame-%%02d.png -an \\\n"+
		"  -vf \"fps=12,scale=trunc(iw/2)*2:trunc(ih/2)*2,format=yuv420p\" \\\n"+
		"  -c:v libx264 -profile:v baseline -level 3.1 -preset fast -crf 23 -pix_fmt yuv420p \\\n"+
		"  -movflags +faststart /tmp/nw-preview/interaction.mp4; then\n"+
		"  rm -f /tmp/nw-preview/interaction.mp4\n"+
		"  %s -y -loglevel error -framerate 0.45 -i /tmp/frame-%%02d.png \\\n"+
		"    -vf \"fps=10,split[s0][s1];[s0]palettegen=max_colors=128[p];[s1][p]paletteuse=dither=bayer\" \\\n"+
		"    -loop 0 /tmp/nw-preview/interaction.gif\n"+
		"fi\n", ffmpegPath, ffmpegPath)
	animRes, animOutDir, animErr := sbRunner.ExecWithOutputDir(ctx, st, "/work",
		[]string{"/bin/sh", "-c", script.String()}, nil, 120*time.Second)
	if animOutDir != "" {
		defer os.RemoveAll(animOutDir)
	}
	if animErr != nil {
		return artifacts, fmt.Errorf("合成循环动图失败: %w", animErr)
	}
	if animRes.ExitCode != 0 || animRes.TimedOut {
		return artifacts, fmt.Errorf("合成循环动图失败（退出码 %d）：%s", animRes.ExitCode, tailText(animRes.Stdout, 400))
	}
	animArtifacts, animCollectErr := CollectSafeMedia(animOutDir, dstDir, "storyboard-interaction", "storyboard",
		"交互演示动图：操作步骤循环演示（依据代码生成，非实机像素）", 1)
	_ = os.RemoveAll(animOutDir)
	if animCollectErr != nil {
		return artifacts, animCollectErr
	}
	return append(artifacts, animArtifacts...), nil
}

// RenderChangedSVGs rasterizes up to 3 added/modified .svg files from the PR diff inside the
// offline unprivileged bwrap sandbox and composes real before/after icon PNGs with Go's
// standard image/png + image/draw. Deleted/renamed-away .svg paths absent in headSHA are skipped
// silently without consuming slots or emitting error notes.
func RenderChangedSVGs(ctx context.Context, sbRunner *sandbox.Runner, repoPath, worktreeDir string, env []string, baseSHA, headSHA string, touchedPaths []string, dstDir string) ([]Artifact, error) {
	return RenderChangedSVGsLimit(ctx, sbRunner, repoPath, worktreeDir, env, baseSHA, headSHA, touchedPaths, dstDir, maxSVGDiffFiles)
}

// RenderChangedSVGsLimit behaves identically to RenderChangedSVGs while bounding output to at
// most maxFiles (clamped into [1, maxSVGDiffFiles]) so callers can fill remaining visual slots
// without wasting sandbox work or truncating higher-priority storyboard animations.
func RenderChangedSVGsLimit(ctx context.Context, sbRunner *sandbox.Runner, repoPath, worktreeDir string, env []string, baseSHA, headSHA string, touchedPaths []string, dstDir string, maxFiles int) ([]Artifact, error) {
	if sbRunner == nil {
		return nil, errors.New("沙箱运行器为空")
	}
	if maxFiles <= 0 || maxFiles > maxSVGDiffFiles {
		maxFiles = maxSVGDiffFiles
	}
	candidates := selectCandidateSVGPaths(touchedPaths)
	if len(candidates) == 0 {
		return nil, nil
	}
	workDir := worktreeDir
	if strings.TrimSpace(workDir) == "" {
		workDir = repoPath
	}
	var paths []string
	for _, rel := range candidates {
		if len(paths) >= maxFiles {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		exists, catErr := gitObjectExistsAtRev(ctx, workDir, env, headSHA, rel)
		if catErr != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !exists {
			continue
		}
		paths = append(paths, rel)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	rsvgPath, err := sandboxVisibleTool("rsvg-convert")
	if err != nil {
		return nil, err
	}
	st, cleanup, err := sbRunner.PrepareToolStage(nil, sandbox.StageOptions{NoTools: true})
	if err != nil {
		return nil, fmt.Errorf("准备图标渲染沙箱失败: %w", err)
	}
	defer cleanup()

	var artifacts []Artifact
	var firstErr error
	noteErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	for idx, rel := range paths {
		if ctx.Err() != nil {
			noteErr(ctx.Err())
			break
		}
		headBytes, hErr := gitShowFileBounded(ctx, workDir, env, headSHA, rel, maxSVGSourceBytes)
		if hErr != nil || len(headBytes) == 0 {
			noteErr(fmt.Errorf("读取 %s 的新版 SVG 失败", rel))
			continue
		}
		var baseBytes []byte
		if strings.TrimSpace(baseSHA) != "" {
			if b, bErr := gitShowFileBounded(ctx, workDir, env, baseSHA, rel, maxSVGSourceBytes); bErr == nil && len(b) > 0 {
				baseBytes = b
			}
		}
		headPNG, rErr := rasterizeSVGBytes(ctx, sbRunner, st, rsvgPath, fmt.Sprintf("icon-%02d-head.svg", idx+1), headBytes)
		if rErr != nil {
			noteErr(rErr)
			continue
		}
		var basePNG []byte
		if len(baseBytes) > 0 {
			if b, bErr := rasterizeSVGBytes(ctx, sbRunner, st, rsvgPath, fmt.Sprintf("icon-%02d-base.svg", idx+1), baseBytes); bErr == nil {
				basePNG = b
			}
		}
		composed, cErr := composeIconDiffPNG(basePNG, headPNG)
		if cErr != nil {
			noteErr(cErr)
			continue
		}
		outName := fmt.Sprintf("svg-diff-%02d.png", len(artifacts)+1)
		if _, wErr := writeArtifactAtomic(dstDir, outName, composed); wErr != nil {
			noteErr(wErr)
			continue
		}
		caption := fmt.Sprintf("真实图标渲染：%s（改前 vs 改后）", rel)
		if len(basePNG) == 0 {
			caption = fmt.Sprintf("真实图标渲染：%s（新增图标）", rel)
		}
		sum := sha256.Sum256(composed)
		artifacts = append(artifacts, Artifact{
			Kind:     "photo",
			Filename: outName,
			Caption:  caption,
			Source:   "svg_diff",
			SHA256:   hex.EncodeToString(sum[:]),
			Bytes:    int64(len(composed)),
		})
	}
	if len(artifacts) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return artifacts, firstErr
}

func selectCandidateSVGPaths(touchedPaths []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, p := range touchedPaths {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "../") || strings.Contains(p, "..") || strings.ContainsAny(p, "\x00\n\r") {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(p), ".svg") {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func gitObjectExistsAtRev(ctx context.Context, dir string, env []string, rev, relPath string) (bool, error) {
	rev = strings.TrimSpace(rev)
	if rev == "" || strings.TrimSpace(dir) == "" {
		return false, nil
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotePath=false", "cat-file", "-e", rev+":"+relPath)
	cmd.Dir = dir
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		return false, err
	}
	return true, nil
}

func rasterizeSVGBytes(ctx context.Context, sbRunner *sandbox.Runner, st *sandbox.Stage, rsvgPath, name string, svgBytes []byte) ([]byte, error) {
	hostSVG := filepath.Join(st.Work, name)
	if err := os.WriteFile(hostSVG, svgBytes, 0o644); err != nil {
		return nil, err
	}
	guestSVG := "/work/" + name
	res, outDir, err := sbRunner.ExecWithOutputDir(ctx, st, "/work",
		[]string{rsvgPath, "-w", "256", "-f", "png", guestSVG, "-o", "/tmp/nw-preview/icon.png"},
		nil, 60*time.Second)
	if outDir != "" {
		defer os.RemoveAll(outDir)
	}
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 || res.TimedOut {
		return nil, fmt.Errorf("栅格化 %s 失败（退出码 %d）", name, res.ExitCode)
	}
	return readNoFollowBounded(filepath.Join(outDir, "icon.png"), MaxPhotoBytes)
}

func composeIconDiffPNG(beforePNG, afterPNG []byte) ([]byte, error) {
	afterImg, err := png.Decode(bytes.NewReader(afterPNG))
	if err != nil {
		return nil, fmt.Errorf("解码新版图标 PNG 失败: %w", err)
	}
	var beforeImg image.Image
	if len(beforePNG) > 0 {
		beforeImg, err = png.Decode(bytes.NewReader(beforePNG))
		if err != nil {
			beforeImg = nil
		}
	}
	const iconSize = 256
	const pad = 24
	width := iconSize*2 + pad*3
	height := iconSize + pad*2
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	drawCheckerboard(canvas)
	if beforeImg != nil {
		drawScaledIcon(canvas, beforeImg, pad, pad, iconSize)
		drawScaledIcon(canvas, afterImg, pad*2+iconSize, pad, iconSize)
		sep := image.NewUniform(color.RGBA{R: 0x94, G: 0xa3, B: 0xb8, A: 0xff})
		draw.Draw(canvas, image.Rect(pad+iconSize+pad/2-1, pad, pad+iconSize+pad/2+1, pad+iconSize), sep, image.Point{}, draw.Src)
	} else {
		drawScaledIcon(canvas, afterImg, pad+iconSize/2, pad, iconSize)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func drawCheckerboard(dst *image.RGBA) {
	light := image.NewUniform(color.RGBA{R: 0xf8, G: 0xfa, B: 0xfc, A: 0xff})
	dark := image.NewUniform(color.RGBA{R: 0xe2, G: 0xe8, B: 0xf0, A: 0xff})
	const cell = 16
	b := dst.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y += cell {
		for x := b.Min.X; x < b.Max.X; x += cell {
			u := light
			if ((x/cell)+(y/cell))%2 == 1 {
				u = dark
			}
			draw.Draw(dst, image.Rect(x, y, x+cell, y+cell), u, image.Point{}, draw.Src)
		}
	}
}

func drawScaledIcon(dst *image.RGBA, src image.Image, x, y, size int) {
	sb := src.Bounds()
	if sb.Dx() <= 0 || sb.Dy() <= 0 {
		return
	}
	rect := image.Rect(x, y, x+size, y+size)
	draw.Draw(dst, rect, image.NewUniform(color.RGBA{R: 0x0f, G: 0x17, B: 0x2a, A: 0x33}), image.Point{}, draw.Over)
	draw.Draw(dst, rect, src, sb.Min, draw.Over)
}

func gitShowFileBounded(ctx context.Context, dir string, env []string, rev, relPath string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(rev) == "" {
		return nil, errors.New("empty revision")
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotePath=false", "show", rev+":"+relPath)
	cmd.Dir = dir
	cmd.Env = env
	lb := &limitedBuffer{limit: maxBytes}
	var stderr bytes.Buffer
	cmd.Stdout = lb
	cmd.Stderr = &limitedBufferWriter{buf: &stderr, limit: 8 << 10}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git show %s:%s: %w %s", rev, relPath, err, strings.TrimSpace(stderr.String()))
	}
	if lb.exceeded {
		return nil, fmt.Errorf("git show %s:%s exceeds %d bytes", rev, relPath, maxBytes)
	}
	return lb.buf.Bytes(), nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int64
	exceeded bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit > 0 && int64(l.buf.Len()+len(p)) > l.limit {
		l.exceeded = true
		remaining := int(l.limit) - l.buf.Len()
		if remaining > 0 {
			_, _ = l.buf.Write(p[:remaining])
		}
		return len(p), errors.New("output exceeds limit")
	}
	return l.buf.Write(p)
}

type limitedBufferWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *limitedBufferWriter) Write(p []byte) (int, error) {
	if w.limit > 0 && w.buf.Len()+len(p) > w.limit {
		remaining := w.limit - w.buf.Len()
		if remaining > 0 {
			_, _ = w.buf.Write(p[:remaining])
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

func tailText(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[len(r)-max:])
}

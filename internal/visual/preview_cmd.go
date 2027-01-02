package visual

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/sandbox"
)

// RunPreviewCmd executes the host-configured real-device capture command inside the offline
// unprivileged bwrap sandbox (timeout 120s, outputs written to $NIGHTWATCH_PREVIEW_DIR=/tmp/nw-preview)
// and collects up to 4 validated real screenshots/GIFs with source "preview_cmd".
func RunPreviewCmd(ctx context.Context, sbRunner *sandbox.Runner, st *sandbox.Stage, previewCmd, dstDir, repoName string, prNumber int) ([]Artifact, error) {
	if sbRunner == nil {
		return nil, errors.New("沙箱运行器为空")
	}
	cmdStr := strings.TrimSpace(previewCmd)
	if cmdStr == "" {
		return nil, errors.New("preview_cmd 为空")
	}
	if st == nil {
		var (
			cleanup func()
			err     error
		)
		st, cleanup, err = sbRunner.PrepareToolStage(nil, sandbox.StageOptions{NoTools: true})
		if err != nil {
			return nil, fmt.Errorf("准备实机出图沙箱失败: %w", err)
		}
		defer cleanup()
	}
	res, outDir, err := sbRunner.ExecWithOutputDir(ctx, st, "/work",
		[]string{"/bin/sh", "-c", cmdStr}, nil, 120*time.Second)
	if outDir != "" {
		defer os.RemoveAll(outDir)
	}
	if err != nil {
		return nil, fmt.Errorf("实机出图命令执行失败: %w", err)
	}
	if res.ExitCode != 0 || res.TimedOut {
		return nil, fmt.Errorf("实机出图命令失败（退出码 %d）：%s", res.ExitCode, tailText(res.Stdout, 400))
	}
	name := strings.TrimSpace(repoName)
	if name == "" {
		name = "repository"
	}
	return CollectSafeMedia(outDir, dstDir, "preview", "preview_cmd",
		fmt.Sprintf("实机截图：%s PR #%d", name, prNumber), 4)
}

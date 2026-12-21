package audio

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"rpg-transcriber/internal/config"
)

// decodePCM owns the decoder and reaps it even when the consumer stops early.
func decodePCM(ctx context.Context, cfg config.Config, path string, consume func(io.Reader) error) error {
	return decodeFilteredPCM(ctx, cfg, path, nil, "", consume)
}

func decodeFilteredPCM(ctx context.Context, cfg config.Config, path string, inputArgs []string, filter string, consume func(io.Reader) error) error {
	args := append([]string{"-nostdin", "-v", "error", "-xerror"}, inputArgs...)
	args = append(args, "-i", path, "-map", "0:a:0")
	if filter != "" {
		args = append(args, "-af", filter)
	}
	args = append(args, "-f", "s16le", "-c:a", "pcm_s16le", "-ac", "1", "-ar", "16000", "-")
	cmd := exec.CommandContext(ctx, cfg.FFmpegPath, args...)
	var stderr vadStderr
	cmd.Stderr = &stderr
	pcm, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer pcm.Close()
	// Closing the pipe also unblocks reads if the configured decoder forks.
	stop := context.AfterFunc(ctx, func() { _ = pcm.Close() })
	defer stop()
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("VAD decode %s: %w", filepath.Base(path), err)
	}
	detectErr := consume(pcm)
	if detectErr != nil {
		_ = cmd.Process.Kill()
		_ = pcm.Close()
	}
	waitErr := cmd.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if detectErr != nil {
		return fmt.Errorf("VAD %s: %w", filepath.Base(path), detectErr)
	}
	if waitErr != nil {
		return fmt.Errorf("VAD decode %s: %w: %s", filepath.Base(path), waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Bound error output as well as PCM input on long/corrupt recordings.
type vadStderr struct{ buf bytes.Buffer }

func (b *vadStderr) Write(p []byte) (int, error) {
	_, _ = b.buf.Write(p[:min(len(p), 4096-b.buf.Len())])
	return len(p), nil
}

func (b *vadStderr) String() string { return b.buf.String() }

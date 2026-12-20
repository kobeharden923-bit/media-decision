package jobs

import (
	"context"
	"fmt"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// TaskNotification holds the human-readable fields of an OS desktop alert
// emitted when a screening task finishes.
type TaskNotification struct {
	Title    string
	Subtitle string
	Body     string
}

// Notifier delivers a desktop notification for a completed screening task.
type Notifier func(context.Context, TaskNotification) error

// BuildTaskNotification formats a system notification for terminal screening
// states (done / failed). User-initiated pauses and cancellations return ok=false.
func BuildTaskNotification(ctx context.Context, st *store.Store, task protocol.ScreeningTask) (TaskNotification, bool) {
	if task.Status != protocol.TaskStatusDone && task.Status != protocol.TaskStatusFailed {
		return TaskNotification{}, false
	}
	sourceName := ""
	if st != nil && task.SourceID != "" {
		if src, err := st.GetSource(ctx, task.SourceID); err == nil && src != nil {
			sourceName = strings.TrimSpace(src.Name)
		}
	}
	n := TaskNotification{Title: "Decision Hub"}
	if task.Status == protocol.TaskStatusFailed {
		if sourceName != "" {
			n.Subtitle = "筛选失败 · " + sourceName
		} else {
			n.Subtitle = "筛选失败"
		}
		parts := []string{fmt.Sprintf("已完成 %d/%d 项", task.DoneCount, task.TotalCount)}
		if msg := truncateNotifyText(task.LastError, 80); msg != "" {
			parts = append(parts, msg)
		}
		n.Body = strings.Join(parts, " · ")
		return n, true
	}

	if sourceName != "" {
		n.Subtitle = "筛选完成 · " + sourceName
	} else {
		n.Subtitle = "筛选完成"
	}

	var parts []string
	parts = append(parts, fmt.Sprintf("共处理 %d 项", task.DoneCount))
	if st != nil && task.SourceID != "" && task.RuleSignature != "" {
		if page, err := st.ListAssets(ctx, protocol.AssetQuery{
			SourceID:      task.SourceID,
			RuleSignature: task.RuleSignature,
			Page:          1,
			PageSize:      1,
		}); err == nil {
			c := page.Counts
			parts = append(parts, fmt.Sprintf("保留 %d / 待复核 %d / 过滤 %d", c.Kept, c.Review, c.Filtered))
		}
	}
	if task.ErrorCount > 0 {
		parts = append(parts, fmt.Sprintf("错误 %d", task.ErrorCount))
	}
	body := strings.Join(parts, " · ")
	if dur := formatTaskDuration(task.StartedAt, task.FinishedAt); dur != "" {
		body += "（用时 " + dur + "）"
	}
	n.Body = body
	return n, true
}

func formatTaskDuration(startedAt, finishedAt *string) string {
	if startedAt == nil || finishedAt == nil {
		return ""
	}
	s, err1 := time.Parse(time.RFC3339, strings.TrimSpace(*startedAt))
	f, err2 := time.Parse(time.RFC3339, strings.TrimSpace(*finishedAt))
	if err1 != nil || err2 != nil || f.Before(s) {
		return ""
	}
	secs := int(f.Sub(s).Round(time.Second) / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%d秒", secs)
	}
	mins := secs / 60
	rem := secs % 60
	if mins < 60 {
		if rem == 0 {
			return fmt.Sprintf("%d分", mins)
		}
		return fmt.Sprintf("%d分%d秒", mins, rem)
	}
	hours := mins / 60
	remMin := mins % 60
	return fmt.Sprintf("%d小时%d分", hours, remMin)
}

func truncateNotifyText(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func darwinOsascriptArgs(n TaskNotification) []string {
	title := strings.TrimSpace(n.Title)
	if title == "" {
		title = "Decision Hub"
	}
	subtitle := strings.TrimSpace(n.Subtitle)
	body := strings.TrimSpace(n.Body)
	if subtitle != "" {
		return []string{
			"-e", "on run argv",
			"-e", `display notification (item 1 of argv) with title (item 2 of argv) subtitle (item 3 of argv) sound name "Glass"`,
			"-e", "end run",
			"--", body, title, subtitle,
		}
	}
	return []string{
		"-e", "on run argv",
		"-e", `display notification (item 1 of argv) with title (item 2 of argv) sound name "Glass"`,
		"-e", "end run",
		"--", body, title,
	}
}

// SendDesktopNotification triggers a native OS notification without shelling
// through string interpolation. Unsupported platforms are a no-op.
func SendDesktopNotification(ctx context.Context, n TaskNotification) error {
	if ctx == nil {
		ctx = context.Background()
	}
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.CommandContext(ctx, "/usr/bin/osascript", darwinOsascriptArgs(n)...)
		return cmd.Run()
	case "linux":
		bin, err := exec.LookPath("notify-send")
		if err != nil {
			return nil
		}
		title := strings.TrimSpace(n.Title)
		if n.Subtitle != "" {
			title = title + " - " + strings.TrimSpace(n.Subtitle)
		}
		cmd := exec.CommandContext(ctx, bin, "--", title, strings.TrimSpace(n.Body))
		return cmd.Run()
	default:
		return nil
	}
}

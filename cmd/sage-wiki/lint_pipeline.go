package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/xoai/sage-wiki/internal/cli"
	"github.com/xoai/sage-wiki/internal/compiler"
	"github.com/xoai/sage-wiki/pkg/engine"
)

var lintPipelineCmd = &cobra.Command{
	Use:   "pipeline",
	Short: "Inspect processing node anomalies and repair selected documents",
	Long:  "Scan compile_items, FTS/vector stores, .manifest.json, summaries, and articles for anomalies or skipped nodes, list findings for interactive selection, and re-run only selected nodes.",
	RunE:  runLintPipeline,
}

func init() {
	lintPipelineCmd.Flags().Bool("dry-run", false, "List anomalies without resetting or executing any nodes")
	lintPipelineCmd.Flags().Bool("all", false, "Select all findings without interactive confirmation")
	lintPipelineCmd.Flags().Bool("reset-only", false, "Reset selected failed/missing node flags to pending without executing them")
	lintCmd.AddCommand(lintPipelineCmd)
}

func runLintPipeline(cmd *cobra.Command, args []string) error {
	dir, _ := filepath.Abs(projectDir)
	cfgPath := resolveConfigPath(dir)

	dryRun, _ := cmd.Flags().GetBool("dry-run")
	selectAll, _ := cmd.Flags().GetBool("all")
	resetOnly, _ := cmd.Flags().GetBool("reset-only")

	report, err := compiler.LintPipelineWithConfig(dir, cfgPath)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if outputFormat == "json" && (dryRun || len(report.Findings) == 0) {
		fmt.Fprintln(out, cli.FormatJSON(true, report, ""))
		return nil
	}

	if len(report.Findings) == 0 {
		fmt.Fprintf(out, "检查完成：共扫描 %d 个文档，未发现处理节点异常。\n", report.TotalItems)
		return nil
	}

	if outputFormat != "json" {
		printPipelineReport(out, report)
	}

	if dryRun {
		return nil
	}

	var selected []compiler.PipelineFinding
	if selectAll {
		selected = append(selected, report.Findings...)
	} else {
		if outputFormat == "json" {
			return fmt.Errorf("--format json requires --dry-run or --all in non-interactive mode")
		}
		fmt.Fprint(out, "\n输入要处理的文件编号（如 1,3 或 1-3 或 all，回车/q 取消）: ")
		reader := bufio.NewReader(cmd.InOrStdin())
		line, readErr := reader.ReadString('\n')
		if readErr != nil && len(line) == 0 {
			fmt.Fprintln(out, "已取消，未做任何修改。")
			return nil
		}
		indices, parseErr := compiler.ParseSelection(line, len(report.Findings))
		if parseErr != nil {
			return parseErr
		}
		if len(indices) == 0 {
			fmt.Fprintln(out, "已取消，未做任何修改。")
			return nil
		}
		for _, idx := range indices {
			selected = append(selected, report.Findings[idx])
		}
	}

	unlock, lockErr := engine.AcquireWorkspaceLock(dir)
	if lockErr != nil {
		return fmt.Errorf("lint pipeline: workspace %s is already in use by another sage-wiki process (stop serve/compile first): %w", dir, lockErr)
	}
	defer unlock()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	repairRes, err := compiler.RepairPipelineIssues(ctx, dir, selected, compiler.RepairOpts{
		ConfigPath: cfgPath,
		ResetOnly:  resetOnly,
		Progress:   compiler.NewProgress(),
	})

	if outputFormat == "json" {
		if err != nil {
			fmt.Fprintln(out, cli.FormatJSON(false, repairRes, err.Error()))
			return err
		}
		fmt.Fprintln(out, cli.FormatJSON(true, repairRes, ""))
		return nil
	}

	if len(repairRes.SkippedActiveLease) > 0 {
		fmt.Fprintf(out, "已跳过正在被 worker 持锁处理的文档: %s\n", strings.Join(repairRes.SkippedActiveLease, ", "))
	}

	if resetOnly {
		fmt.Fprintf(out, "已完成最小粒度重置：%d 个文档已恢复为 pending，清理残留=%d，等待 worker 或 compile 执行。\n", repairRes.ResetCount, repairRes.DeletedCount)
		return err
	}

	fmt.Fprintf(
		out,
		"节点修复完成：重置=%d，删除残留=%d，索引=%d，向量=%d，摘要=%d，概念=%d，文章=%d，完成更新=%d，错误=%d\n",
		repairRes.ResetCount,
		repairRes.DeletedCount,
		repairRes.Indexed,
		repairRes.Embedded,
		repairRes.Summarized,
		repairRes.ConceptsExtracted,
		repairRes.ArticlesWritten,
		len(repairRes.UpdatedPaths),
		repairRes.Errors,
	)
	return err
}

func printPipelineReport(out interface{ Write([]byte) (int, error) }, report *compiler.PipelineLintReport) {
	fmt.Fprintf(out, "共扫描 %d 个文档，发现 %d 个存在节点异常的文档：\n", report.TotalItems, len(report.Findings))
	for i, f := range report.Findings {
		leaseNote := ""
		if f.ActiveLease {
			leaseNote = fmt.Sprintf(" [持有有效租约: %s until %s]", f.LeaseOwner, f.LeaseUntil)
		}
		fmt.Fprintf(out, "\n[%d] %s (tier=%d status=%s)%s\n", i+1, f.SourcePath, f.Tier, f.Status, leaseNote)
		for _, iss := range f.Issues {
			fmt.Fprintf(out, "    - [%s] %s\n", iss.Rule, iss.Description)
		}
		if f.DeleteQueueItem {
			fmt.Fprintln(out, "    -> 待执行操作: 删除残留队列记录")
		} else if len(f.ResetPasses) > 0 {
			fmt.Fprintf(out, "    -> 待重跑节点: %s\n", strings.Join(f.ResetPasses, ", "))
		}
	}
}

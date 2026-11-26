#!/usr/bin/env python3
"""sage-wiki 流水线节点巡检与精准修复脚本（类似 lint）。"""

from __future__ import annotations

import json
import sqlite3
import subprocess
from collections import Counter
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path


@dataclass(frozen=True)
class Config:
    project_dir: Path = Path("/Users/luoshuhui/Documents/sage-wiki/Science")
    sage_wiki_bin: str = "/Users/luoshuhui/bin/sage-wiki"
    fix_mode: bool = False
    run_compile: bool = False
    min_summary_bytes: int = 200
    min_article_bytes: int = 100


@dataclass(frozen=True)
class Finding:
    rule: str
    stage: str
    source_path: str
    detail: str
    reset_action: str


ACTION_PRIORITY = {
    "delete_item": 6,
    "reset_tier0": 5,
    "reset_tier1": 4,
    "reset_tier3_drop_summary": 3,
    "reset_tier3": 2,
    "reset_queue": 1,
}


def parse_utc_timestamp(raw: str) -> datetime | None:
    if not raw:
        return None
    text = raw.strip()
    if len(text) < 19:
        return None
    # 支持 RFC3339 (2026-11-25T14:14:32Z) 与 SQLite datetime('now')
    core = text[:19].replace(" ", "T")
    return datetime.strptime(core, "%Y-%m-%dT%H:%M:%S").replace(tzinfo=timezone.utc)


def load_manifest(manifest_path: Path) -> dict:
    if not manifest_path.exists():
        return {"sources": {}, "concepts": {}}
    data = json.loads(manifest_path.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        return {"sources": {}, "concepts": {}}
    return data


def collect_findings(cfg: Config) -> tuple[list[Finding], set[str], int]:
    db_path = cfg.project_dir / ".sage" / "wiki.db"
    manifest_path = cfg.project_dir / ".manifest.json"
    if not db_path.exists():
        print(f"未找到数据库: {db_path}")
        return [], set(), 0

    conn = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    conn.row_factory = sqlite3.Row
    cur = conn.cursor()

    items = cur.execute(
        """
        SELECT source_path, status, tier, lease_until, error, error_count,
               pass_indexed, pass_embedded, pass_summarized, pass_extracted, pass_written
        FROM compile_items
        ORDER BY source_path
        """
    ).fetchall()

    entry_ids = {row[0] for row in cur.execute("SELECT id FROM entries").fetchall()}
    vec_chunk_docs = {
        row[0] for row in cur.execute("SELECT DISTINCT doc_id FROM vec_chunks").fetchall()
    }
    vec_entry_ids = {
        row[0] for row in cur.execute("SELECT id FROM vec_entries").fetchall()
    }
    conn.close()

    manifest = load_manifest(manifest_path)
    mf_sources = manifest.get("sources") or {}
    mf_concepts = manifest.get("concepts") or {}

    covered_sources: set[str] = set()
    source_to_concepts: dict[str, list[tuple[str, dict]]] = {}
    for cname, cdata in mf_concepts.items():
        for sp in cdata.get("sources") or []:
            covered_sources.add(sp)
            source_to_concepts.setdefault(sp, []).append((cname, cdata))

    now_utc = datetime.now(timezone.utc)
    active_leased: set[str] = set()
    findings: list[Finding] = []

    for row in items:
        sp = row["source_path"]
        status = row["status"]
        tier = row["tier"]
        src_abs = (cfg.project_dir / sp).resolve()

        if status == "leased":
            lease_dt = parse_utc_timestamp(row["lease_until"] or "")
            if lease_dt is not None and lease_dt > now_utc:
                active_leased.add(sp)
            else:
                findings.append(
                    Finding(
                        rule="stale_lease",
                        stage="queue",
                        source_path=sp,
                        detail=f"租约已过期 ({row['lease_until'] or 'unknown'})",
                        reset_action="reset_queue",
                    )
                )

        if not src_abs.exists():
            findings.append(
                Finding(
                    rule="ghost_queue_item",
                    stage="source",
                    source_path=sp,
                    detail="磁盘源文件不存在",
                    reset_action="delete_item",
                )
            )
            continue

        if status == "failed":
            err_msg = (row["error"] or "").replace("\n", " ")[:120]
            findings.append(
                Finding(
                    rule="failed_item",
                    stage="queue",
                    source_path=sp,
                    detail=f"队列标记失败 (error_count={row['error_count']}): {err_msg}",
                    reset_action="reset_queue",
                )
            )

        if row["pass_indexed"] == 1:
            if f"src:{sp}" not in entry_ids and sp not in entry_ids:
                findings.append(
                    Finding(
                        rule="missing_fts_entry",
                        stage="tier0-index",
                        source_path=sp,
                        detail="pass_indexed=1 但 entries 表缺少索引记录",
                        reset_action="reset_tier0",
                    )
                )

        if row["pass_embedded"] == 1:
            src_key = f"src:{sp}"
            if src_key not in vec_chunk_docs and src_key not in vec_entry_ids:
                findings.append(
                    Finding(
                        rule="missing_vectors",
                        stage="tier1-embed",
                        source_path=sp,
                        detail="pass_embedded=1 但 vec_chunks 与 vec_entries 均无向量",
                        reset_action="reset_tier1",
                    )
                )

        if sp in active_leased or tier < 3:
            continue

        mf_entry = mf_sources.get(sp) or {}
        summary_rel = mf_entry.get("summary_path") or ""
        summary_abs = cfg.project_dir / summary_rel if summary_rel else None

        if status == "done" or row["pass_summarized"] == 1:
            if not summary_rel or summary_abs is None or not summary_abs.exists():
                findings.append(
                    Finding(
                        rule="missing_or_short_summary",
                        stage="pass1-summarize",
                        source_path=sp,
                        detail=f"摘要文件缺失 ({summary_rel or '未登记 summary_path'})",
                        reset_action="reset_tier3_drop_summary",
                    )
                )
            elif summary_abs.stat().st_size < cfg.min_summary_bytes:
                size = summary_abs.stat().st_size
                findings.append(
                    Finding(
                        rule="missing_or_short_summary",
                        stage="pass1-summarize",
                        source_path=sp,
                        detail=f"摘要文件过短 ({size} < {cfg.min_summary_bytes} bytes)",
                        reset_action="reset_tier3_drop_summary",
                    )
                )

        if status == "done" or (row["pass_extracted"] == 1 and row["pass_written"] == 1):
            if sp not in covered_sources:
                findings.append(
                    Finding(
                        rule="zero_concepts_extracted",
                        stage="pass2-extract",
                        source_path=sp,
                        detail="文档已完成但未关联任何概念文章",
                        reset_action="reset_tier3",
                    )
                )
            else:
                for cname, cdata in source_to_concepts.get(sp, []):
                    art_rel = cdata.get("article_path") or ""
                    art_abs = cfg.project_dir / art_rel if art_rel else None
                    if not art_rel or art_abs is None or not art_abs.exists():
                        findings.append(
                            Finding(
                                rule="missing_concept_article",
                                stage="pass3-write",
                                source_path=sp,
                                detail=f"关联概念 {cname} 的文章文件缺失 ({art_rel})",
                                reset_action="reset_tier3",
                            )
                        )
                        break
                    if art_abs.stat().st_size < cfg.min_article_bytes:
                        size = art_abs.stat().st_size
                        findings.append(
                            Finding(
                                rule="missing_concept_article",
                                stage="pass3-write",
                                source_path=sp,
                                detail=f"关联概念 {cname} 的文章过短 ({size} < {cfg.min_article_bytes} bytes)",
                                reset_action="reset_tier3",
                            )
                        )
                        break

    return findings, active_leased, len(items)


def has_active_sage_wiki_process() -> bool:
    proc = subprocess.run(
        ["pgrep", "-f", r"sage-wiki.*(serve|compile)"],
        capture_output=True,
        text=True,
        check=False,
    )
    return proc.returncode == 0


def merge_actions(findings: list[Finding]) -> dict[str, str]:
    merged: dict[str, str] = {}
    for f in findings:
        prev = merged.get(f.source_path)
        if prev is None or ACTION_PRIORITY[f.reset_action] > ACTION_PRIORITY[prev]:
            merged[f.source_path] = f.reset_action
    return merged


def apply_fixes(cfg: Config, actions: dict[str, str]) -> int:
    db_path = cfg.project_dir / ".sage" / "wiki.db"
    manifest = load_manifest(cfg.project_dir / ".manifest.json")
    mf_sources = manifest.get("sources") or {}

    conn = sqlite3.connect(str(db_path))
    cur = conn.cursor()
    applied = 0

    for sp, action in sorted(actions.items()):
        if action == "delete_item":
            cur.execute("DELETE FROM compile_items WHERE source_path = ?", (sp,))
        elif action == "reset_queue":
            cur.execute(
                """
                UPDATE compile_items
                SET status='pending', error=NULL, error_count=0, attempts=0,
                    lease_owner=NULL, lease_until=NULL
                WHERE source_path = ?
                """,
                (sp,),
            )
        elif action == "reset_tier0":
            cur.execute(
                """
                UPDATE compile_items
                SET status='pending', pass_indexed=0, error=NULL, error_count=0,
                    attempts=0, lease_owner=NULL, lease_until=NULL
                WHERE source_path = ?
                """,
                (sp,),
            )
        elif action == "reset_tier1":
            cur.execute(
                """
                UPDATE compile_items
                SET status='pending', pass_embedded=0, error=NULL, error_count=0,
                    attempts=0, lease_owner=NULL, lease_until=NULL
                WHERE source_path = ?
                """,
                (sp,),
            )
        elif action in ("reset_tier3", "reset_tier3_drop_summary"):
            if action == "reset_tier3_drop_summary":
                summary_rel = (mf_sources.get(sp) or {}).get("summary_path") or ""
                if summary_rel:
                    summary_abs = cfg.project_dir / summary_rel
                    if summary_abs.exists():
                        summary_abs.unlink()
                cur.execute(
                    """
                    UPDATE compile_items
                    SET status='pending', pass_summarized=0, pass_extracted=0,
                        pass_written=0, summary_path=NULL, error=NULL, error_count=0,
                        attempts=0, lease_owner=NULL, lease_until=NULL
                    WHERE source_path = ?
                    """,
                    (sp,),
                )
            else:
                cur.execute(
                    """
                    UPDATE compile_items
                    SET status='pending', pass_summarized=0, pass_extracted=0,
                        pass_written=0, error=NULL, error_count=0, attempts=0,
                        lease_owner=NULL, lease_until=NULL
                    WHERE source_path = ?
                    """,
                    (sp,),
                )
        applied += 1

    conn.commit()
    conn.close()
    return applied


def print_report(findings: list[Finding], active_leased: set[str], total_items: int) -> None:
    print(f"扫描总任务数: {total_items} | 活跃租约中(跳过检查): {len(active_leased)} | 发现异常: {len(findings)}")
    if not findings:
        print("所有流水线节点状态正常。")
        return

    counts = Counter(f.rule for f in findings)
    print("\n按规则统计:")
    for rule, count in sorted(counts.items()):
        print(f"  - {rule}: {count}")

    print("\n异常明细:")
    for f in findings:
        print(f"  [{f.rule}] ({f.stage}) {f.source_path}")
        print(f"      原因: {f.detail}")
        print(f"      建议动作: {f.reset_action}")


def main() -> int:
    cfg = Config()
    findings, active_leased, total_items = collect_findings(cfg)
    print_report(findings, active_leased, total_items)

    if not findings:
        return 0

    if not cfg.fix_mode:
        print("\n当前为只读巡检模式 (Config.fix_mode = False)，未修改任何数据。")
        return 0

    if active_leased or has_active_sage_wiki_process():
        print("\n检测到正在运行的 sage-wiki 进程或未过期租约，已拒绝修改数据库。请先停止服务后再执行修复。")
        return 1

    actions = merge_actions(findings)
    applied = apply_fixes(cfg, actions)
    print(f"\n已按最小粒度重置 {applied} 个文档的异常节点。")

    if cfg.run_compile and applied > 0:
        print(f"正在调用 {cfg.sage_wiki_bin} compile 重新执行对应节点...")
        proc = subprocess.run([cfg.sage_wiki_bin, "compile"], cwd=cfg.project_dir, check=False)
        return proc.returncode

    return 0


if __name__ == "__main__":
    raise SystemExit(main())

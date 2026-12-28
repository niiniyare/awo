#!/usr/bin/env python3
"""
loc.py - Minimal LOC analyzer for Termux.

Default output: one line per language with total lines.

Flags:
    -f, --files       per-file line counts
    -d, --folders     group output by folder
    -b, --breakdown   show code / blank / comment split
    -v, --verbose     shorthand for -f -d -b
    --csv FILE        export CSV
    --json FILE       export JSON
    --exclude NAME    skip extra folder (repeatable)
    --min-lines N     hide files smaller than N lines
"""

import argparse
import csv
import json
import os
import shutil
import sys
from collections import defaultdict
from pathlib import Path

# ---------------------------------------------------------------------------
# Language table: ext -> (name, line_comment_prefixes, block_comment_pair)
# ---------------------------------------------------------------------------
LANGUAGES = {
    ".py": ("Python", ["#"], None), ".pyw": ("Python", ["#"], None),
    ".pyi": ("Python", ["#"], None),
    ".js": ("JavaScript", ["//"], ("/*", "*/")),
    ".mjs": ("JavaScript", ["//"], ("/*", "*/")),
    ".cjs": ("JavaScript", ["//"], ("/*", "*/")),
    ".jsx": ("JavaScript", ["//"], ("/*", "*/")),
    ".ts": ("TypeScript", ["//"], ("/*", "*/")),
    ".tsx": ("TypeScript", ["//"], ("/*", "*/")),
    ".html": ("HTML", [], ("<!--", "-->")),
    ".htm": ("HTML", [], ("<!--", "-->")),
    ".css": ("CSS", [], ("/*", "*/")),
    ".scss": ("SCSS", ["//"], ("/*", "*/")),
    ".vue": ("Vue", ["//"], ("/*", "*/")),
    ".c": ("C", ["//"], ("/*", "*/")),
    ".h": ("C Header", ["//"], ("/*", "*/")),
    ".cpp": ("C++", ["//"], ("/*", "*/")),
    ".cc": ("C++", ["//"], ("/*", "*/")),
    ".hpp": ("C++ Header", ["//"], ("/*", "*/")),
    ".cs": ("C#", ["//"], ("/*", "*/")),
    ".java": ("Java", ["//"], ("/*", "*/")),
    ".kt": ("Kotlin", ["//"], ("/*", "*/")),
    ".swift": ("Swift", ["//"], ("/*", "*/")),
    ".go": ("Go", ["//"], ("/*", "*/")),
    ".rs": ("Rust", ["//"], ("/*", "*/")),
    ".rb": ("Ruby", ["#"], None),
    ".php": ("PHP", ["//", "#"], ("/*", "*/")),
    ".lua": ("Lua", ["--"], ("--[[", "]]")),
    ".r": ("R", ["#"], None),
    ".sh": ("Shell", ["#"], None),
    ".bash": ("Shell", ["#"], None),
    ".zsh": ("Shell", ["#"], None),
    ".dart": ("Dart", ["//"], ("/*", "*/")),
    ".json": ("JSON", [], None),
    ".yaml": ("YAML", ["#"], None),
    ".yml": ("YAML", ["#"], None),
    ".toml": ("TOML", ["#"], None),
    ".xml": ("XML", [], ("<!--", "-->")),
    ".sql": ("SQL", ["--"], ("/*", "*/")),
    ".md": ("Markdown", [], None),
    ".m": ("Objective-C", ["//"], ("/*", "*/")),
}

DEFAULT_EXCLUDE = {
    ".git", ".svn", ".hg", "node_modules", "__pycache__", ".venv", "venv",
    "env", "dist", "build", "target", "out", ".idea", ".vscode",
    ".mypy_cache", ".pytest_cache", ".ruff_cache", "coverage", ".next",
    ".nuxt", ".cache", "vendor", "bin", "obj", ".gradle", "Pods",
    ".dart_tool", ".terraform", "site-packages",
}

# Colors — disabled when piped or NO_COLOR set
NO_COLOR = (not sys.stdout.isatty()) or bool(os.environ.get("NO_COLOR"))

def c(code, s):
    return s if NO_COLOR else f"\033[{code}m{s}\033[0m"

BOLD    = lambda s: c("1", s)
DIM     = lambda s: c("2", s)
CYAN    = lambda s: c("36", s)
GREEN   = lambda s: c("32", s)
YELLOW  = lambda s: c("33", s)
MAGENTA = lambda s: c("35", s)

def term_width():
    try:
        return shutil.get_terminal_size(fallback=(80, 24)).columns
    except Exception:
        return 80

def trunc_left(text, width):
    """Truncate from the left so the filename tail stays visible."""
    if len(text) <= width:
        return text
    if width <= 1:
        return "…"
    return "…" + text[-(width - 1):]

def detect_language(path):
    ext = path.suffix.lower()
    if ext in LANGUAGES:
        return LANGUAGES[ext]
    name = path.name.lower()
    if name == "dockerfile" or name.startswith("dockerfile."):
        return ("Dockerfile", ["#"], None)
    if name in ("makefile", "gnumakefile"):
        return ("Makefile", ["#"], None)
    return ("Other", [], None)

def is_binary(path):
    try:
        with open(path, "rb") as f:
            return b"\x00" in f.read(1024)
    except OSError:
        return True

def analyze_file(path):
    stats = {"total": 0, "code": 0, "blank": 0, "comment": 0}
    _, line_prefixes, block = detect_language(path)
    b_start, b_end = block if block else (None, None)

    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            in_block = False
            for raw in f:
                stats["total"] += 1
                line = raw.strip()
                if not line:
                    stats["blank"] += 1
                    continue
                if b_start:
                    if in_block:
                        stats["comment"] += 1
                        if b_end in line:
                            in_block = False
                        continue
                    if line.startswith(b_start):
                        stats["comment"] += 1
                        if b_end not in line[len(b_start):]:
                            in_block = True
                        continue
                if any(line.startswith(p) for p in line_prefixes):
                    stats["comment"] += 1
                else:
                    stats["code"] += 1
    except (OSError, UnicodeDecodeError):
        pass
    return stats

def human(n):
    if n < 1000:
        return str(n)
    if n < 1_000_000:
        return f"{n/1000:.1f}k"
    return f"{n/1_000_000:.1f}M"

def bar(value, maxv, width):
    if maxv <= 0 or width <= 0:
        return ""
    filled = int(round(width * value / maxv))
    return "#" * filled + "-" * (width - filled)


# ---------------------------------------------------------------------------
# Rendering
# ---------------------------------------------------------------------------

def collect(root, exclude, min_lines):
    """Walk tree, return (tree, skipped_bin, unknown)."""
    tree = defaultdict(lambda: defaultdict(list))
    skipped_bin = unknown = 0

    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if d not in exclude]
        for fname in filenames:
            fpath = Path(dirpath) / fname
            lang, _, _ = detect_language(fpath)
            if lang == "Other":
                unknown += 1
                continue
            if is_binary(fpath):
                skipped_bin += 1
                continue
            stats = analyze_file(fpath)
            if stats["total"] < min_lines:
                continue
            rel = fpath.relative_to(root)
            folder = str(rel.parent) if str(rel.parent) != "." else "(root)"
            tree[folder][lang].append({"file": rel.name, **stats})
    return tree, skipped_bin, unknown


def lang_rollup(tree):
    """Aggregate per-language across all folders."""
    roll = defaultdict(lambda: {"files": 0, "total": 0, "code": 0,
                                "blank": 0, "comment": 0})
    for langs in tree.values():
        for lang, files in langs.items():
            r = roll[lang]
            r["files"] += len(files)
            for f in files:
                for k in ("total", "code", "blank", "comment"):
                    r[k] += f[k]
    return roll


def render_header(root):
    print()
    print(BOLD("Project: ") + str(root))
    print(DIM("-" * min(term_width(), 60)))


def render_breakdown_header(max_lang, files_col=True):
    """Header line for tables with breakdown columns."""
    parts = [f"{'lang' if not files_col else 'file':<{max_lang}}"]
    if files_col:
        parts.append(f"{'files':>5}")
    parts.append(f"{'total':>7}")
    parts.append(f"{'code':>7}")
    parts.append(f"{'blank':>6}")
    parts.append(f"{'comm':>6}")
    return DIM("  ".join(parts))


def render_language_table(roll, breakdown=False, width=80):
    max_lang = max((len(l) for l in roll), default=8)
    max_lang = max(max_lang, 8)
    gtot = sum(r["total"] for r in roll.values())

    if breakdown:
        print(DIM(f"{'lang':<{max_lang}}  {'files':>5}  {'total':>7}  "
                  f"{'code':>7}  {'blank':>6}  {'comm':>6}"))
        print(DIM("-" * min(width, max_lang + 50)))
        for lang in sorted(roll, key=lambda l: -roll[l]["total"]):
            r = roll[lang]
            print(f"{GREEN(lang):<{max_lang}}  {r['files']:>5}  "
                  f"{human(r['total']):>7}  {human(r['code']):>7}  "
                  f"{human(r['blank']):>6}  {human(r['comment']):>6}")
    else:
        # minimal: lang, files, total, share bar
        bar_w = max(8, min(24, width - max_lang - 30))
        print(DIM(f"{'lang':<{max_lang}}  {'files':>5}  {'total':>7}  "
                  f"{'share'}"))
        print(DIM("-" * min(width, max_lang + 50)))
        for lang in sorted(roll, key=lambda l: -roll[l]["total"]):
            r = roll[lang]
            pct = (r["total"] / gtot * 100) if gtot else 0
            b = bar(r["total"], gtot, bar_w)
            print(f"{GREEN(lang):<{max_lang}}  {r['files']:>5}  "
                  f"{human(r['total']):>7}  {YELLOW(b)} {pct:4.1f}%")

    print(DIM("-" * min(width, max_lang + 50)))
    tf = sum(r["files"] for r in roll.values())
    if breakdown:
        tc = sum(r["code"] for r in roll.values())
        tb = sum(r["blank"] for r in roll.values())
        tm = sum(r["comment"] for r in roll.values())
        print(BOLD(f"{'TOTAL':<{max_lang}}  {tf:>5}  {human(gtot):>7}  "
                   f"{human(tc):>7}  {human(tb):>6}  {human(tm):>6}"))
    else:
        print(BOLD(f"{'TOTAL':<{max_lang}}  {tf:>5}  {human(gtot):>7}"))


def render_files_under(files, breakdown=False, width=80):
    """Print per-file rows indented (no header — caller prints one)."""
    max_name = max(20, min(width - 45, 45))
    for f in sorted(files, key=lambda x: -x["total"]):
        nm = trunc_left(f["file"], max_name)
        if breakdown:
            print(f"    {nm:<{max_name}}  {human(f['total']):>7}  "
                  f"{human(f['code']):>7}  {human(f['blank']):>6}  "
                  f"{human(f['comment']):>6}")
        else:
            print(f"    {nm:<{max_name}}  {human(f['total']):>7}")


def render_folder_block(folder, langs, breakdown=False, show_files=False,
                        width=80):
    files_total = sum(len(v) for v in langs.values())
    lines_total = sum(f["total"] for v in langs.values() for f in v)
    print()
    print(f"{CYAN(folder + '/')}  " +
          DIM(f"({files_total} files, {human(lines_total)} lines)"))

    for lang in sorted(langs, key=lambda l: -sum(f["total"] for f in langs[l])):
        files = langs[lang]
        ltot = sum(f["total"] for f in files)
        lcode = sum(f["code"] for f in files)
        lb = sum(f["blank"] for f in files)
        lc = sum(f["comment"] for f in files)

        if breakdown:
            print(f"  {GREEN(lang):<16} {len(files):>3}f  "
                  f"{human(ltot):>7}  {human(lcode):>7}  "
                  f"{human(lb):>6}  {human(lc):>6}")
        else:
            print(f"  {GREEN(lang):<16} {len(files):>3}f  {human(ltot):>7}")

        if show_files:
            render_files_under(files, breakdown=breakdown, width=width)


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

def run(args):
    root = Path(args.path).resolve()
    if not root.exists():
        print(c("31", f"error: path not found: {root}"))
        sys.exit(1)

    # -v implies everything
    show_files    = args.files    or args.verbose
    show_folders  = args.folders  or args.verbose
    show_breakdown = args.breakdown or args.verbose

    exclude = DEFAULT_EXCLUDE | set(args.exclude or [])
    W = term_width()

    tree, skipped_bin, unknown = collect(root, exclude, args.min_lines)
    if not tree:
        print(YELLOW("No source files found."))
        return

    render_header(root)

    if show_folders:
        # Grouped by folder. Per-file appears inside each language block.
        # If user wants files but NOT folders, we still show a flat language
        # table with files listed under each language.
        for folder in sorted(tree):
            render_folder_block(folder, tree[folder],
                                breakdown=show_breakdown,
                                show_files=show_files, width=W)

        print()
        print(BOLD("Summary by language"))
        print(DIM("-" * min(W, 60)))
        roll = lang_rollup(tree)
        render_language_table(roll, breakdown=show_breakdown, width=W)
    else:
        # Flat language table (default or -f)
        roll = lang_rollup(tree)
        render_language_table(roll, breakdown=show_breakdown, width=W)

        if show_files:
            print()
            print(BOLD("Files"))
            print(DIM("-" * min(W, 60)))
            for lang in sorted(roll, key=lambda l: -roll[l]["total"]):
                print()
                print(GREEN(lang))
                # Gather all files of this language across folders
                all_files = []
                for folder, langs in tree.items():
                    if lang in langs:
                        for f in langs[lang]:
                            display = f["file"]
                            if folder != "(root)":
                                display = f"{folder}/{f['file']}"
                            all_files.append({**f, "file": display})
                render_files_under(all_files, breakdown=show_breakdown, width=W)

    # Notes
    if skipped_bin or unknown:
        notes = []
        if skipped_bin:
            notes.append(f"{skipped_bin} binary")
        if unknown:
            notes.append(f"{unknown} unknown")
        print()
        print(DIM(f"skipped: {', '.join(notes)}"))

    # Exports
    if args.csv:
        with open(args.csv, "w", newline="", encoding="utf-8") as f:
            w = csv.writer(f)
            w.writerow(["folder", "language", "file", "total", "code",
                        "blank", "comment"])
            for folder, langs in tree.items():
                for lang, files in langs.items():
                    for fi in files:
                        w.writerow([folder, lang, fi["file"], fi["total"],
                                    fi["code"], fi["blank"], fi["comment"]])
        print(DIM(f"csv: {args.csv}"))

    if args.json:
        roll = lang_rollup(tree)
        payload = {
            "root": str(root),
            "totals": {
                "files": sum(r["files"] for r in roll.values()),
                "lines": sum(r["total"] for r in roll.values()),
            },
            "by_language": dict(roll),
            "by_folder": {
                folder: {lang: files for lang, files in langs.items()}
                for folder, langs in tree.items()
            },
        }
        with open(args.json, "w", encoding="utf-8") as f:
            json.dump(payload, f, indent=2)
        print(DIM(f"json: {args.json}"))

    print()


def main():
    p = argparse.ArgumentParser(
        description="Minimal LOC analyzer for Termux. "
                    "Default: language + total lines only.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(
            "examples:\n"
            "  loc                 # languages + total lines\n"
            "  loc -f              # also list files\n"
            "  loc -f -b           # files + code/blank/comment split\n"
            "  loc -d              # group by folder\n"
            "  loc -d -f           # folders with files under each\n"
            "  loc -v              # everything (-f -d -b)\n"
        ),
    )
    p.add_argument("path", nargs="?", default=".")
    p.add_argument("-f", "--files", action="store_true",
                   help="show per-file line counts")
    p.add_argument("-d", "--folders", action="store_true",
                   help="group output by folder")
    p.add_argument("-b", "--breakdown", action="store_true",
                   help="show code/blank/comment split")
    p.add_argument("-v", "--verbose", action="store_true",
                   help="shorthand for -f -d -b")
    p.add_argument("--csv", metavar="FILE")
    p.add_argument("--json", metavar="FILE")
    p.add_argument("--exclude", action="append", default=[],
                   help="extra folder to skip (repeatable)")
    p.add_argument("--min-lines", type=int, default=1,
                   help="hide files smaller than N lines")
    args = p.parse_args()
    run(args)


if __name__ == "__main__":
    main()

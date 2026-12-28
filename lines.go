// loc.go - Minimal LOC analyzer for Termux.
//
// Default output: one line per language with total lines.
//
// Flags:
//
//	-f, --files       per-file line counts
//	-d, --folders     group output by folder
//	-b, --breakdown   show code / blank / comment split
//	-v, --verbose     shorthand for -f -d -b
//	--csv FILE        export CSV
//	--json FILE       export JSON
//	--exclude NAME    skip extra folder (repeatable)
//	--min-lines N     hide files smaller than N lines
package main

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unsafe"
)

// ---------------------------------------------------------------------------
// Language table
// ---------------------------------------------------------------------------

type LangDef struct {
	Name        string
	LineComment []string
	BlockStart  string
	BlockEnd    string
}

var languages = map[string]LangDef{
	".py":    {"Python", []string{"#"}, "", ""},
	".pyw":   {"Python", []string{"#"}, "", ""},
	".pyi":   {"Python", []string{"#"}, "", ""},
	".js":    {"JavaScript", []string{"//"}, "/*", "*/"},
	".mjs":   {"JavaScript", []string{"//"}, "/*", "*/"},
	".cjs":   {"JavaScript", []string{"//"}, "/*", "*/"},
	".jsx":   {"JavaScript", []string{"//"}, "/*", "*/"},
	".ts":    {"TypeScript", []string{"//"}, "/*", "*/"},
	".tsx":   {"TypeScript", []string{"//"}, "/*", "*/"},
	".html":  {"HTML", nil, "<!--", "-->"},
	".htm":   {"HTML", nil, "<!--", "-->"},
	".css":   {"CSS", nil, "/*", "*/"},
	".scss":  {"SCSS", []string{"//"}, "/*", "*/"},
	".vue":   {"Vue", []string{"//"}, "/*", "*/"},
	".c":     {"C", []string{"//"}, "/*", "*/"},
	".h":     {"C Header", []string{"//"}, "/*", "*/"},
	".cpp":   {"C++", []string{"//"}, "/*", "*/"},
	".cc":    {"C++", []string{"//"}, "/*", "*/"},
	".hpp":   {"C++ Header", []string{"//"}, "/*", "*/"},
	".cs":    {"C#", []string{"//"}, "/*", "*/"},
	".java":  {"Java", []string{"//"}, "/*", "*/"},
	".kt":    {"Kotlin", []string{"//"}, "/*", "*/"},
	".swift": {"Swift", []string{"//"}, "/*", "*/"},
	".go":    {"Go", []string{"//"}, "/*", "*/"},
	".rs":    {"Rust", []string{"//"}, "/*", "*/"},
	".rb":    {"Ruby", []string{"#"}, "", ""},
	".php":   {"PHP", []string{"//", "#"}, "/*", "*/"},
	".lua":   {"Lua", []string{"--"}, "--[[", "]]"},
	".r":     {"R", []string{"#"}, "", ""},
	".sh":    {"Shell", []string{"#"}, "", ""},
	".bash":  {"Shell", []string{"#"}, "", ""},
	".zsh":   {"Shell", []string{"#"}, "", ""},
	".dart":  {"Dart", []string{"//"}, "/*", "*/"},
	".json":  {"JSON", nil, "", ""},
	".yaml":  {"YAML", []string{"#"}, "", ""},
	".yml":   {"YAML", []string{"#"}, "", ""},
	".toml":  {"TOML", []string{"#"}, "", ""},
	".xml":   {"XML", nil, "<!--", "-->"},
	".sql":   {"SQL", []string{"--"}, "/*", "*/"},
	".md":    {"Markdown", nil, "", ""},
	".m":     {"Objective-C", []string{"//"}, "/*", "*/"},
}

var defaultExclude = map[string]bool{
	".git": true, ".svn": true, ".hg": true, "node_modules": true,
	"__pycache__": true, ".venv": true, "venv": true, "env": true,
	"dist": true, "build": true, "target": true, "out": true,
	".idea": true, ".vscode": true, ".mypy_cache": true,
	".pytest_cache": true, ".ruff_cache": true, "coverage": true,
	".next": true, ".nuxt": true, ".cache": true, "vendor": true,
	"bin": true, "obj": true, ".gradle": true, "Pods": true,
	".dart_tool": true, ".terraform": true, "site-packages": true,
}

// ---------------------------------------------------------------------------
// File stats
// ---------------------------------------------------------------------------

type FileStat struct {
	File    string `json:"file"`
	Total   int    `json:"total"`
	Code    int    `json:"code"`
	Blank   int    `json:"blank"`
	Comment int    `json:"comment"`
}

type LangRollup struct {
	Files   int `json:"files"`
	Total   int `json:"total"`
	Code    int `json:"code"`
	Blank   int `json:"blank"`
	Comment int `json:"comment"`
}

func detectLanguage(path string) LangDef {
	ext := strings.ToLower(filepath.Ext(path))
	if def, ok := languages[ext]; ok {
		return def
	}
	name := strings.ToLower(filepath.Base(path))
	if name == "dockerfile" || strings.HasPrefix(name, "dockerfile.") {
		return LangDef{"Dockerfile", []string{"#"}, "", ""}
	}
	if name == "makefile" || name == "gnumakefile" {
		return LangDef{"Makefile", []string{"#"}, "", ""}
	}
	return LangDef{"Other", nil, "", ""}
}

func isBinary(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	buf := make([]byte, 1024)
	n, _ := f.Read(buf)
	for i := 0; i < n; i++ {
		if buf[i] == 0 {
			return true
		}
	}
	return false
}

func analyzeFile(path string, def LangDef) FileStat {
	st := FileStat{File: filepath.Base(path)}
	f, err := os.Open(path)
	if err != nil {
		return st
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	// Large buffer for long lines
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	inBlock := false
	for scanner.Scan() {
		st.Total++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			st.Blank++
			continue
		}
		if def.BlockStart != "" {
			if inBlock {
				st.Comment++
				if strings.Contains(line, def.BlockEnd) {
					inBlock = false
				}
				continue
			}
			if strings.HasPrefix(line, def.BlockStart) {
				st.Comment++
				rest := line[len(def.BlockStart):]
				if !strings.Contains(rest, def.BlockEnd) {
					inBlock = true
				}
				continue
			}
		}
		isComment := false
		for _, p := range def.LineComment {
			if strings.HasPrefix(line, p) {
				isComment = true
				break
			}
		}
		if isComment {
			st.Comment++
		} else {
			st.Code++
		}
	}
	return st
}

// ---------------------------------------------------------------------------
// Terminal helpers
// ---------------------------------------------------------------------------

var noColor = detectNoColor()

func detectNoColor() bool {
	if os.Getenv("NO_COLOR") != "" {
		return true
	}
	// Check if stdout is a TTY via ioctl
	var ws [4]uint16
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		os.Stdout.Fd(),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	return errno != 0
}

func termWidth() int {
	// Try COLUMNS env first
	if w := os.Getenv("COLUMNS"); w != "" {
		var n int
		fmt.Sscanf(w, "%d", &n)
		if n > 0 {
			return n
		}
	}
	// Then ioctl
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		os.Stdout.Fd(),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	if errno == 0 && ws.Col > 0 {
		return int(ws.Col)
	}
	return 80
}

func color(code, s string) string {
	if noColor {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

func bold(s string) string   { return color("1", s) }
func dim(s string) string    { return color("2", s) }
func cyan(s string) string   { return color("36", s) }
func green(s string) string  { return color("32", s) }
func yellow(s string) string { return color("33", s) }

func truncLeft(s string, w int) string {
	if len(s) <= w {
		return s
	}
	if w <= 1 {
		return "…"
	}
	// Handle multi-byte: simple rune-based truncation from left
	runes := []rune(s)
	if len(runes) <= w {
		return s
	}
	return "…" + string(runes[len(runes)-(w-1):])
}

func human(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1_000_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
}

func bar(value, maxv, width int) string {
	if maxv <= 0 || width <= 0 {
		return ""
	}
	filled := (value*width + maxv/2) / maxv
	if filled > width {
		filled = width
	}
	return strings.Repeat("#", filled) + strings.Repeat("-", width-filled)
}

func padRight(s string, w int) string {
	n := w - len([]rune(s))
	if n <= 0 {
		return s
	}
	return s + strings.Repeat(" ", n)
}

func padLeft(s string, w int) string {
	n := w - len([]rune(s))
	if n <= 0 {
		return s
	}
	return strings.Repeat(" ", n) + s
}

// ---------------------------------------------------------------------------
// Collection
// ---------------------------------------------------------------------------

type Tree map[string]map[string][]FileStat

func collect(root string, exclude map[string]bool, minLines int) (Tree, int, int) {
	tree := Tree{}
	skippedBin := 0
	unknown := 0

	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			if path != root && exclude[info.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		def := detectLanguage(path)
		if def.Name == "Other" {
			unknown++
			return nil
		}
		if isBinary(path) {
			skippedBin++
			return nil
		}
		st := analyzeFile(path, def)
		if st.Total < minLines {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		folder := filepath.Dir(rel)
		if folder == "." {
			folder = "(root)"
		}
		if tree[folder] == nil {
			tree[folder] = map[string][]FileStat{}
		}
		tree[folder][def.Name] = append(tree[folder][def.Name], st)
		return nil
	})
	return tree, skippedBin, unknown
}

func langRollup(tree Tree) map[string]*LangRollup {
	roll := map[string]*LangRollup{}
	for _, langs := range tree {
		for lang, files := range langs {
			r := roll[lang]
			if r == nil {
				r = &LangRollup{}
				roll[lang] = r
			}
			r.Files += len(files)
			for _, f := range files {
				r.Total += f.Total
				r.Code += f.Code
				r.Blank += f.Blank
				r.Comment += f.Comment
			}
		}
	}
	return roll
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

type Options struct {
	ShowFiles     bool
	ShowFolders   bool
	ShowBreakdown bool
}

func renderHeader(root string) {
	fmt.Println()
	fmt.Println(bold("Project: ") + root)
	line := termWidth()
	if line > 60 {
		line = 60
	}
	fmt.Println(dim(strings.Repeat("-", line)))
}

func renderLanguageTable(roll map[string]*LangRollup, breakdown bool) {
	maxLang := 8
	for l := range roll {
		if len(l) > maxLang {
			maxLang = len(l)
		}
	}
	W := termWidth()
	var gtot int
	for _, r := range roll {
		gtot += r.Total
	}

	// Sort by total desc
	langs := make([]string, 0, len(roll))
	for l := range roll {
		langs = append(langs, l)
	}
	sort.Slice(langs, func(i, j int) bool {
		return roll[langs[i]].Total > roll[langs[j]].Total
	})

	lineW := maxLang + 50
	if lineW > W {
		lineW = W
	}

	if breakdown {
		fmt.Println(dim(
			padRight("lang", maxLang) + "  " +
				padLeft("files", 5) + "  " +
				padLeft("total", 7) + "  " +
				padLeft("code", 7) + "  " +
				padLeft("blank", 6) + "  " +
				padLeft("comm", 6)))
		fmt.Println(dim(strings.Repeat("-", lineW)))
		for _, l := range langs {
			r := roll[l]
			fmt.Printf("%s  %s  %s  %s  %s  %s\n",
				padRight(green(l), maxLang),
				padLeft(fmt.Sprintf("%d", r.Files), 5),
				padLeft(human(r.Total), 7),
				padLeft(human(r.Code), 7),
				padLeft(human(r.Blank), 6),
				padLeft(human(r.Comment), 6))
		}
	} else {
		barW := W - maxLang - 30
		if barW < 8 {
			barW = 8
		}
		if barW > 24 {
			barW = 24
		}
		fmt.Println(dim(
			padRight("lang", maxLang) + "  " +
				padLeft("files", 5) + "  " +
				padLeft("total", 7) + "  share"))
		fmt.Println(dim(strings.Repeat("-", lineW)))
		for _, l := range langs {
			r := roll[l]
			pct := 0.0
			if gtot > 0 {
				pct = float64(r.Total) / float64(gtot) * 100
			}
			b := bar(r.Total, gtot, barW)
			fmt.Printf("%s  %s  %s  %s %5.1f%%\n",
				padRight(green(l), maxLang),
				padLeft(fmt.Sprintf("%d", r.Files), 5),
				padLeft(human(r.Total), 7),
				yellow(b), pct)
		}
	}

	fmt.Println(dim(strings.Repeat("-", lineW)))
	var tf int
	for _, r := range roll {
		tf += r.Files
	}
	if breakdown {
		var tc, tb, tm int
		for _, r := range roll {
			tc += r.Code
			tb += r.Blank
			tm += r.Comment
		}
		fmt.Printf("%s  %s  %s  %s  %s  %s\n",
			bold(padRight("TOTAL", maxLang)),
			padLeft(fmt.Sprintf("%d", tf), 5),
			padLeft(human(gtot), 7),
			padLeft(human(tc), 7),
			padLeft(human(tb), 6),
			padLeft(human(tm), 6))
	} else {
		fmt.Printf("%s  %s  %s\n",
			bold(padRight("TOTAL", maxLang)),
			padLeft(fmt.Sprintf("%d", tf), 5),
			padLeft(human(gtot), 7))
	}
}

func renderFilesUnder(files []FileStat, breakdown bool) {
	W := termWidth()
	maxName := W - 45
	if maxName < 20 {
		maxName = 20
	}
	if maxName > 45 {
		maxName = 45
	}

	sorted := make([]FileStat, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Total > sorted[j].Total })

	for _, f := range sorted {
		nm := truncLeft(f.File, maxName)
		if breakdown {
			fmt.Printf("    %s  %s  %s  %s  %s\n",
				padRight(nm, maxName),
				padLeft(human(f.Total), 7),
				padLeft(human(f.Code), 7),
				padLeft(human(f.Blank), 6),
				padLeft(human(f.Comment), 6))
		} else {
			fmt.Printf("    %s  %s\n",
				padRight(nm, maxName),
				padLeft(human(f.Total), 7))
		}
	}
}

func renderFolderBlock(folder string, langs map[string][]FileStat, opts Options) {
	totalFiles := 0
	totalLines := 0
	for _, files := range langs {
		totalFiles += len(files)
		for _, f := range files {
			totalLines += f.Total
		}
	}
	fmt.Println()
	fmt.Println(cyan(folder+"/") + "  " +
		dim(fmt.Sprintf("(%d files, %s lines)", totalFiles, human(totalLines))))

	langNames := make([]string, 0, len(langs))
	for l := range langs {
		langNames = append(langNames, l)
	}
	sort.Slice(langNames, func(i, j int) bool {
		ti, tj := 0, 0
		for _, f := range langs[langNames[i]] {
			ti += f.Total
		}
		for _, f := range langs[langNames[j]] {
			tj += f.Total
		}
		return ti > tj
	})

	for _, lang := range langNames {
		files := langs[lang]
		ltot, lcode, lbl, lc := 0, 0, 0, 0
		for _, f := range files {
			ltot += f.Total
			lcode += f.Code
			lbl += f.Blank
			lc += f.Comment
		}
		if opts.ShowBreakdown {
			fmt.Printf("  %s %sf  %s  %s  %s  %s\n",
				padRight(green(lang), 16),
				padLeft(fmt.Sprintf("%d", len(files)), 3),
				padLeft(human(ltot), 7),
				padLeft(human(lcode), 7),
				padLeft(human(lbl), 6),
				padLeft(human(lc), 6))
		} else {
			fmt.Printf("  %s %sf  %s\n",
				padRight(green(lang), 16),
				padLeft(fmt.Sprintf("%d", len(files)), 3),
				padLeft(human(ltot), 7))
		}
		if opts.ShowFiles {
			renderFilesUnder(files, opts.ShowBreakdown)
		}
	}
}

// ---------------------------------------------------------------------------
// Exports
// ---------------------------------------------------------------------------

func exportCSV(path string, tree Tree) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	defer w.Flush()
	w.Write([]string{"folder", "language", "file", "total", "code", "blank", "comment"})
	// Deterministic order
	folders := make([]string, 0, len(tree))
	for k := range tree {
		folders = append(folders, k)
	}
	sort.Strings(folders)
	for _, folder := range folders {
		langs := tree[folder]
		langNames := make([]string, 0, len(langs))
		for l := range langs {
			langNames = append(langNames, l)
		}
		sort.Strings(langNames)
		for _, lang := range langNames {
			for _, fi := range langs[lang] {
				w.Write([]string{
					folder, lang, fi.File,
					fmt.Sprintf("%d", fi.Total),
					fmt.Sprintf("%d", fi.Code),
					fmt.Sprintf("%d", fi.Blank),
					fmt.Sprintf("%d", fi.Comment),
				})
			}
		}
	}
	return nil
}

func exportJSON(path, root string, tree Tree) error {
	roll := langRollup(tree)
	var totalFiles, totalLines int
	for _, r := range roll {
		totalFiles += r.Files
		totalLines += r.Total
	}
	payload := map[string]any{
		"root": root,
		"totals": map[string]int{
			"files": totalFiles,
			"lines": totalLines,
		},
		"by_language": roll,
		"by_folder":   tree,
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(payload)
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	var (
		files     = flag.Bool("f", false, "show per-file line counts")
		folders   = flag.Bool("d", false, "group output by folder")
		breakdown = flag.Bool("b", false, "show code/blank/comment split")
		verbose   = flag.Bool("v", false, "shorthand for -f -d -b")
		csvOut    = flag.String("csv", "", "export CSV to file")
		jsonOut   = flag.String("json", "", "export JSON to file")
		minLines  = flag.Int("min-lines", 1, "hide files smaller than N lines")
	)
	var excludes multiFlag
	flag.Var(&excludes, "exclude", "extra folder to skip (repeatable)")

	// Long-form aliases
	flag.BoolVar(files, "files", *files, "alias for -f")
	flag.BoolVar(folders, "folders", *folders, "alias for -d")
	flag.BoolVar(breakdown, "breakdown", *breakdown, "alias for -b")
	flag.BoolVar(verbose, "verbose", *verbose, "alias for -v")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [flags] [path]\n\n", os.Args[0])
		fmt.Fprintln(os.Stderr, "Minimal LOC analyzer. Default: language + total lines.")
		fmt.Fprintln(os.Stderr, "\nFlags:")
		flag.PrintDefaults()
		fmt.Fprintln(os.Stderr, "\nExamples:")
		fmt.Fprintln(os.Stderr, "  loc                 # languages + total lines")
		fmt.Fprintln(os.Stderr, "  loc -f              # also list files")
		fmt.Fprintln(os.Stderr, "  loc -f -b           # files + code/blank/comment split")
		fmt.Fprintln(os.Stderr, "  loc -d              # group by folder")
		fmt.Fprintln(os.Stderr, "  loc -d -f           # folders with files under each")
		fmt.Fprintln(os.Stderr, "  loc -v              # everything (-f -d -b)")
	}

	flag.Parse()

	root := "."
	if flag.NArg() > 0 {
		root = flag.Arg(0)
	}
	absRoot, err := filepath.Abs(root)
	if err == nil {
		root = absRoot
	}
	if _, err := os.Stat(root); err != nil {
		fmt.Fprintln(os.Stderr, color("31", "error: path not found: "+root))
		os.Exit(1)
	}

	opts := Options{
		ShowFiles:     *files || *verbose,
		ShowFolders:   *folders || *verbose,
		ShowBreakdown: *breakdown || *verbose,
	}

	exclude := map[string]bool{}
	for k := range defaultExclude {
		exclude[k] = true
	}
	for _, e := range excludes {
		exclude[e] = true
	}

	tree, skippedBin, unknown := collect(root, exclude, *minLines)
	if len(tree) == 0 {
		fmt.Println(yellow("No source files found."))
		os.Exit(0)
	}

	renderHeader(root)

	if opts.ShowFolders {
		folders := make([]string, 0, len(tree))
		for k := range tree {
			folders = append(folders, k)
		}
		sort.Strings(folders)
		for _, folder := range folders {
			renderFolderBlock(folder, tree[folder], opts)
		}
		fmt.Println()
		fmt.Println(bold("Summary by language"))
		lineW := termWidth()
		if lineW > 60 {
			lineW = 60
		}
		fmt.Println(dim(strings.Repeat("-", lineW)))
		renderLanguageTable(langRollup(tree), opts.ShowBreakdown)
	} else {
		roll := langRollup(tree)
		renderLanguageTable(roll, opts.ShowBreakdown)

		if opts.ShowFiles {
			fmt.Println()
			fmt.Println(bold("Files"))
			lineW := termWidth()
			if lineW > 60 {
				lineW = 60
			}
			fmt.Println(dim(strings.Repeat("-", lineW)))

			langNames := make([]string, 0, len(roll))
			for l := range roll {
				langNames = append(langNames, l)
			}
			sort.Slice(langNames, func(i, j int) bool {
				return roll[langNames[i]].Total > roll[langNames[j]].Total
			})

			for _, lang := range langNames {
				fmt.Println()
				fmt.Println(green(lang))
				var all []FileStat
				for folder, langs := range tree {
					if files, ok := langs[lang]; ok {
						for _, f := range files {
							display := f.File
							if folder != "(root)" {
								display = folder + "/" + f.File
							}
							all = append(all, FileStat{
								File:    display,
								Total:   f.Total,
								Code:    f.Code,
								Blank:   f.Blank,
								Comment: f.Comment,
							})
						}
					}
				}
				renderFilesUnder(all, opts.ShowBreakdown)
			}
		}
	}

	if skippedBin > 0 || unknown > 0 {
		var notes []string
		if skippedBin > 0 {
			notes = append(notes, fmt.Sprintf("%d binary", skippedBin))
		}
		if unknown > 0 {
			notes = append(notes, fmt.Sprintf("%d unknown", unknown))
		}
		fmt.Println()
		fmt.Println(dim("skipped: " + strings.Join(notes, ", ")))
	}

	if *csvOut != "" {
		if err := exportCSV(*csvOut, tree); err != nil {
			fmt.Fprintln(os.Stderr, color("31", "csv error: "+err.Error()))
		} else {
			fmt.Println(dim("csv: " + *csvOut))
		}
	}
	if *jsonOut != "" {
		if err := exportJSON(*jsonOut, root, tree); err != nil {
			fmt.Fprintln(os.Stderr, color("31", "json error: "+err.Error()))
		} else {
			fmt.Println(dim("json: " + *jsonOut))
		}
	}

	fmt.Println()
}

// Ensure io is used (for potential future extension); keeps import list stable.
var _ = io.EOF

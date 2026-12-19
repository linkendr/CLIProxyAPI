// Command fork-footprint counts the fork's lines in upstream files, so that the
// lines the daily upstream merge must carry cannot grow without a decision.
// Fork lines are the lines `git diff -U0 <base> HEAD` adds plus those it
// removes, where base is HEAD's merge base with -upstream (default
// upstream/main), in files that exist at base. Each such file is a key (its
// path), and so is each top-level Go function or method in it (path:Func or
// path:Recv.Func, doc comment included): an added line counts for the function
// that holds it at HEAD, a removed line for the one that held it at base. The
// default run fails when a key is above its count in -budget (default
// docs/fork-footprint.tsv, one key<TAB>count line per key, a missing key
// counts 0), and when -inventory (default docs/fork-inventory.md) lacks a hook
// row for a file with fork lines or does not name a function with fork lines
// in that file's rows. A hook row is a body row of a Markdown table outside a
// fenced code block, with or without outer pipes: the code spans of its first
// cell are paths, and in its other cells each code span of a list that ends
// in a colon (`Func`: or `A`, `B` and `C`:, a space before the colon allowed)
// is a name that each of those paths gets. The list's items are joined by a
// comma, "and" or both; other text between two spans ends the list, so
// `A` or `B`: and `A`/`B`: name only B, and `A` (`f.go`): and **`A`**: name
// nothing. A code span after a colon, up to the next period in its cell, or in
// other prose is not a name, so `A`: `B` and `C`: names only A and a callee
// cannot stand for the function that holds the fork lines; the check does not
// prove that the holder calls the code named after its colon. A
// backslash-escaped backtick is text. A fence line may have any indent, so a
// fence in a nested list item hides its table. As on GitHub, a fence belongs
// to the list item that holds its opening line (the top level outside a list):
// a line indented less than that item's content ends the item and the fence,
// and a fence line at most three spaces deeper than the content closes it. An
// opening line indented four or more past its item's content (the top level
// included) is indented code on GitHub; this tool reads it as a fence whose
// content starts at that line's indent, so the first non-blank line indented
// less than that ends it (GitHub ends indented code at a line indented less
// than four past the content). A list marker starts an item by these CommonMark
// rules only: not on a thematic break; an item with nothing after its marker
// ends if a blank line follows; and a line that would continue paragraph text
// in the same item starts an item only with a bullet or the number 1 and text
// after it, so a lone - there underlines a heading and 2. continues the
// paragraph. A heading, a thematic break, a table row, indented code, a fence,
// a block quote line and a line of an HTML block (started and ended as GitHub
// does) are not paragraph text. A line indented less than the item that holds
// the paragraph text on the line before, and that starts no block, is a lazy
// continuation of that paragraph: as on GitHub, the item stays open. Inside an
// HTML block, this tool still reads list markers and fences; GitHub does not. A
// function key path:Recv.Func is named by Recv.Func or by Func.
// The inventory check reads HEAD's counts, which are at most the budget's at
// a head within budget. -write rewrites the budget from HEAD's counts. Run it
// in the repository with
// `go run ./scripts/fork-footprint [-write]`. Exit codes: 0 within budget or
// after -write, 1 a check failed, 2 an error (flag, git, parse, missing file,
// an -upstream ref the clone does not have);
// `go run` reports any nonzero code as 1, so build the binary to tell them apart.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

func main() {
	os.Exit(run(".", os.Args[1:], os.Stdout, os.Stderr))
}

// counts maps a key (an upstream file path, or path:Func or path:Recv.Func)
// to the fork's lines in it.
type counts map[string]int

// fileDiff is the fork's change to one upstream file: the base lines it
// removes and the HEAD lines it adds, 1-based. For a .go file the function
// spans of each side that has changed lines are filled in.
type fileDiff struct {
	path      string
	removed   []int
	added     []int
	baseFuncs []funcSpan
	headFuncs []funcSpan
}

// funcSpan is a top-level function or method and its lines, doc comment included.
type funcSpan struct {
	name        string
	first, last int
}

// change is a key whose count differs from its budget.
type change struct {
	key         string
	budget, now int
}

type options struct {
	upstream, budget, inventory string
	write                       bool
}

func run(dir string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("fork-footprint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opt options
	fs.StringVar(&opt.upstream, "upstream", "upstream/main", "upstream ref; the base is HEAD's merge base with it")
	fs.StringVar(&opt.budget, "budget", "docs/fork-footprint.tsv", "budget file, one key<TAB>count line per key")
	fs.StringVar(&opt.inventory, "inventory", "docs/fork-inventory.md", "file whose table rows must name each upstream file and function with fork lines")
	fs.BoolVar(&opt.write, "write", false, "rewrite the budget file from HEAD's counts")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "fork-footprint: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	failed, err := execute(dir, opt, stdout)
	if err != nil {
		fmt.Fprintln(stderr, "fork-footprint:", err)
		return 2
	}
	if failed {
		return 1
	}
	return 0
}

func execute(dir string, opt options, out io.Writer) (failed bool, err error) {
	top, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return false, err
	}
	root := strings.TrimSpace(string(top))
	base, diffs, err := measure(root, opt.upstream)
	if err != nil {
		return false, err
	}
	now := footprint(diffs)
	var files []string
	total := 0
	for _, d := range diffs {
		if n := now[d.path]; n > 0 {
			files = append(files, d.path)
			total += n
		}
	}
	sort.Strings(files)

	inRepo := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(root, path)
	}
	budgetPath := inRepo(opt.budget)
	if opt.write {
		if errWrite := os.WriteFile(budgetPath, []byte(formatBudget(now)), 0o644); errWrite != nil {
			return false, errWrite
		}
		fmt.Fprintf(out, "fork footprint: %d lines in %d upstream files since %.10s; wrote %d keys to %s\n", total, len(files), base, len(now), opt.budget)
		return false, nil
	}
	budget, err := readBudget(budgetPath)
	if err != nil {
		return false, err
	}
	inventory, err := os.ReadFile(inRepo(opt.inventory))
	if err != nil {
		return false, err
	}

	rises, falls := compare(budget, now)
	noRow, unnamed := unhooked(now, files, hookRows(string(inventory)))
	fmt.Fprintf(out, "fork footprint: %d lines in %d upstream files since %.10s\n", total, len(files), base)
	if len(rises) > 0 {
		fmt.Fprintf(out, "FAIL above budget in %s (a key not in the file has budget 0):\n", opt.budget)
		printChanges(out, rises)
		fmt.Fprintln(out, "Move these lines out of upstream files, or raise the budget with -write and say why in the PR.")
	}
	if len(falls) > 0 {
		fmt.Fprintf(out, "note: below budget in %s; lower it with -write:\n", opt.budget)
		printChanges(out, falls)
	}
	if len(noRow) > 0 {
		fmt.Fprintf(out, "FAIL upstream files with fork lines and no hook row in %s:\n", opt.inventory)
		printKeys(out, noRow)
	}
	if len(unnamed) > 0 {
		fmt.Fprintf(out, "FAIL functions with fork lines not named in their file's hook rows in %s:\n", opt.inventory)
		printKeys(out, unnamed)
	}
	return len(rises) > 0 || len(noRow) > 0 || len(unnamed) > 0, nil
}

func printChanges(out io.Writer, changes []change) {
	for _, c := range changes {
		fmt.Fprintf(out, "  %s: budget %d, now %d\n", c.key, c.budget, c.now)
	}
}

func printKeys(out io.Writer, keys []string) {
	for _, k := range keys {
		fmt.Fprintf(out, "  %s\n", k)
	}
}

// measure returns HEAD's merge base with upstream and the fork's change to
// each upstream file, with function spans for .go files.
func measure(root, upstream string) (string, []fileDiff, error) {
	if _, err := git(root, "rev-parse", "--verify", "--quiet", upstream+"^{commit}"); err != nil {
		return "", nil, fmt.Errorf("upstream ref %s does not resolve: this clone has no such ref. %s", upstream, missingRefHint(root, upstream))
	}
	out, err := git(root, "merge-base", "HEAD", upstream)
	if err != nil {
		return "", nil, err
	}
	base := strings.TrimSpace(string(out))
	out, err = git(root, "diff-tree", "-r", "-p", "-U0", "--no-renames", base, "HEAD")
	if err != nil {
		return "", nil, err
	}
	diffs, err := parseDiff(string(out))
	if err != nil {
		return "", nil, err
	}
	for i := range diffs {
		d := &diffs[i]
		if !strings.HasSuffix(d.path, ".go") {
			continue
		}
		if len(d.removed) > 0 {
			if d.baseFuncs, err = funcSpansAt(root, base, d.path); err != nil {
				return "", nil, err
			}
		}
		if len(d.added) > 0 {
			if d.headFuncs, err = funcSpansAt(root, "HEAD", d.path); err != nil {
				return "", nil, err
			}
		}
	}
	return base, diffs, nil
}

func funcSpansAt(root, rev, path string) ([]funcSpan, error) {
	src, err := git(root, "cat-file", "blob", rev+":"+path)
	if err != nil {
		return nil, err
	}
	spans, err := funcSpans(path, src)
	if err != nil {
		return nil, fmt.Errorf("parse %s at %.10s: %w", path, rev, err)
	}
	return spans, nil
}

// missingRefHint says how to get a ref that does not resolve: fetch its branch
// from its remote, add the remote first for upstream, or name another ref. The
// branch is the ref after its remote, cut at a revision suffix (~, ^, :, @{).
func missingRefHint(root, ref string) string {
	const other = "pass -upstream <ref> naming a ref this clone has"
	remote, branch, ok := strings.Cut(ref, "/")
	if i := strings.IndexAny(branch, "~^:"); i >= 0 {
		branch = branch[:i]
	}
	branch, _, _ = strings.Cut(branch, "@{")
	if !ok || remote == "" || branch == "" {
		return "Fetch it, or " + other
	}
	remotes, err := git(root, "remote")
	if err != nil {
		return fmt.Sprintf("Fetch it, or %s (%v)", other, err)
	}
	if slices.Contains(strings.Fields(string(remotes)), remote) {
		return fmt.Sprintf("Fetch it with `git fetch %s %s`, or %s", remote, branch, other)
	}
	if remote == "upstream" {
		return fmt.Sprintf("Add it with `git remote add upstream https://github.com/router-for-me/CLIProxyAPI.git` then `git fetch upstream %s`, or %s", branch, other)
	}
	return "Fetch it, or " + other
}

func git(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// parseDiff reads unified diff output into one fileDiff per file that exists
// on the old side. Files the new side adds have no old side and are left out.
func parseDiff(text string) ([]fileDiff, error) {
	var diffs []fileDiff
	cur := -1
	inHunk := false
	oldLine, newLine := 0, 0
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			cur, inHunk = -1, false
		case !inHunk && strings.HasPrefix(line, "--- "):
			path, ok, err := oldPath(line[len("--- "):])
			if err != nil {
				return nil, err
			}
			if ok {
				diffs = append(diffs, fileDiff{path: path})
				cur = len(diffs) - 1
			}
		case strings.HasPrefix(line, "@@ "):
			var err error
			if oldLine, newLine, err = hunkStarts(line); err != nil {
				return nil, err
			}
			inHunk = true
		case !inHunk || cur < 0 || line == "":
		case line[0] == '-':
			diffs[cur].removed = append(diffs[cur].removed, oldLine)
			oldLine++
		case line[0] == '+':
			diffs[cur].added = append(diffs[cur].added, newLine)
			newLine++
		case line[0] == ' ':
			oldLine++
			newLine++
		}
	}
	return diffs, nil
}

// oldPath reads the name on a "--- " line; ok is false for /dev/null.
func oldPath(name string) (path string, ok bool, err error) {
	name = strings.TrimSuffix(name, "\t")
	if name == "/dev/null" {
		return "", false, nil
	}
	if strings.HasPrefix(name, `"`) {
		unquoted, errUnquote := strconv.Unquote(name)
		if errUnquote != nil {
			return "", false, fmt.Errorf("diff path %s: %w", name, errUnquote)
		}
		name = unquoted
	}
	path, ok = strings.CutPrefix(name, "a/")
	if !ok {
		return "", false, fmt.Errorf("diff path %q has no a/ prefix", name)
	}
	return path, true, nil
}

// hunkStarts reads the first old and new line of "@@ -o[,n] +o[,n] @@".
func hunkStarts(line string) (oldStart, newStart int, err error) {
	fields := strings.Fields(line)
	if len(fields) < 3 || !strings.HasPrefix(fields[1], "-") || !strings.HasPrefix(fields[2], "+") {
		return 0, 0, fmt.Errorf("bad hunk header %q", line)
	}
	oldText, _, _ := strings.Cut(fields[1][1:], ",")
	newText, _, _ := strings.Cut(fields[2][1:], ",")
	if oldStart, err = strconv.Atoi(oldText); err != nil {
		return 0, 0, fmt.Errorf("bad hunk header %q", line)
	}
	if newStart, err = strconv.Atoi(newText); err != nil {
		return 0, 0, fmt.Errorf("bad hunk header %q", line)
	}
	return oldStart, newStart, nil
}

// funcSpans lists the top-level functions and methods of a Go source file.
func funcSpans(path string, src []byte) ([]funcSpan, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var spans []funcSpan
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fn.Name.Name
		if fn.Recv != nil && len(fn.Recv.List) > 0 {
			name = recvName(fn.Recv.List[0].Type) + "." + name
		}
		start := fn.Pos()
		if fn.Doc != nil {
			start = fn.Doc.Pos()
		}
		spans = append(spans, funcSpan{name: name, first: fset.Position(start).Line, last: fset.Position(fn.End()).Line})
	}
	return spans, nil
}

// recvName is a receiver's type name without pointer or type parameters.
func recvName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return types.ExprString(expr)
		}
	}
}

// footprint counts each changed line for its file and, when a function holds
// it on its side of the diff, for that function.
func footprint(diffs []fileDiff) counts {
	c := counts{}
	for _, d := range diffs {
		tally := func(lines []int, funcs []funcSpan) {
			for _, line := range lines {
				c[d.path]++
				for _, f := range funcs {
					if f.first <= line && line <= f.last {
						c[d.path+":"+f.name]++
						break
					}
				}
			}
		}
		tally(d.removed, d.baseFuncs)
		tally(d.added, d.headFuncs)
	}
	return c
}

// compare returns, sorted by key, the keys above their budget and those below it.
func compare(budget, now counts) (rises, falls []change) {
	keys := map[string]bool{}
	for k := range budget {
		keys[k] = true
	}
	for k := range now {
		keys[k] = true
	}
	for _, k := range sortedKeys(keys) {
		c := change{key: k, budget: budget[k], now: now[k]}
		switch {
		case c.now > c.budget:
			rises = append(rises, c)
		case c.now < c.budget:
			falls = append(falls, c)
		}
	}
	return rises, falls
}

// hookRows maps each path named in the first cell of an inventory table's body
// row to the names in the other cells of all its rows. A table is a header row,
// a delimiter row (---|---) and the rows after them up to a line with no pipe;
// the outer pipes of a row are optional. A fenced code block holds no table.
func hookRows(inventory string) map[string]map[string]bool {
	rows := map[string]map[string]bool{}
	lines := strings.Split(inventory, "\n")
	inBody := false
	var items []int
	var openFence fence
	// para is the number of list items around the paragraph text of the line
	// before, or -1 when that line held none. emptyItem is set when the line
	// before started a list item with nothing after its marker. html is the
	// HTML block that the line before left open.
	para, emptyItem := -1, false
	var html htmlBlock
	for i, line := range lines {
		rest := strings.TrimLeft(line, " ")
		indent := len(line) - len(rest)
		if openFence.run != "" {
			if rest == "" || indent >= openFence.content {
				if openFence.closedBy(line) {
					openFence = fence{}
				}
				continue
			}
			openFence = fence{}
		}
		if rest == "" {
			if emptyItem { // as in CommonMark, an item that starts blank ends at a blank line
				items = items[:len(items)-1]
			}
			if len(html.ends) == 0 {
				html = htmlBlock{}
			}
			inBody, para, emptyItem = false, -1, false
			continue
		}
		depth := len(items)
		for len(items) > 0 && items[len(items)-1] > indent {
			items = items[:len(items)-1]
		}
		open := len(items)
		var blanked string
		items, blanked = listItems(items, line, para == open)
		continues := para == open && len(items) == open
		emptyItem = len(items) > open && strings.TrimSpace(blanked) == ""
		if openFence = fenceOpening(blanked, items); openFence.run != "" {
			inBody, para = false, -1
			continue
		}
		col := 0
		if len(items) > 0 {
			col = items[len(items)-1]
		}
		cells := tableCells(line)
		body := inBody && cells != nil
		inBody = body || (cells != nil && i > 0 && tableCells(lines[i-1]) != nil && isDelimiterRow(cells))
		// lazy is set when the line before held paragraph text in an item that
		// this line, indented less, does not reach.
		lazy := para > open && len(items) == open
		para = -1
		switch {
		case html.open:
			html.open = !html.closedBy(line)
		case inBody:
		default:
			if html = htmlStart(blanked, col, continues); html.open {
				html.open = !html.closedBy(line)
			} else if lazy && paragraphText(blanked, col, false) {
				// As on GitHub, a line that starts no block continues that
				// paragraph, and the items around it stay open.
				items = items[:depth]
				para = depth
			} else if paragraphText(blanked, col, continues) {
				para = len(items)
			}
		}
		if !body {
			continue
		}
		var names []string
		for _, cell := range cells[1:] {
			names = append(names, holderNames(cell)...)
		}
		for _, path := range codeSpans(cells[0]) {
			if rows[path] == nil {
				rows[path] = map[string]bool{}
			}
			for _, name := range names {
				rows[path][name] = true
			}
		}
	}
	return rows
}

// fence is the backtick or tilde run that opened a fenced code block and the
// column where the content of the list item that holds it starts (0 at the
// top level). A non-blank line indented less than content ends the item and
// the fence.
type fence struct {
	run     string
	content int
}

// fenceOpening returns the fence that line opens inside the list items whose
// content columns are items, with an empty run when line opens none. Any
// indent is allowed: a line indented four or more past the innermost item's
// content gets its own indent as the fence's content column.
func fenceOpening(line string, items []int) fence {
	rest := strings.TrimLeft(line, " ")
	if rest == "" || (rest[0] != '`' && rest[0] != '~') {
		return fence{}
	}
	run := rest[:runLen(rest, 0)]
	if len(run) < 3 || (run[0] == '`' && strings.Contains(rest[len(run):], "`")) {
		return fence{}
	}
	indent := len(line) - len(rest)
	content := 0
	if len(items) > 0 {
		content = items[len(items)-1]
	}
	if indent-content > 3 {
		content = indent
	}
	return fence{run: run, content: content}
}

// closedBy reports whether line, indented at least f.content, closes the
// fenced code block: a run of the opening character at least as long, with
// nothing after it but spaces, at most three spaces deeper than f.content. A
// deeper fence line is code, so the fence stays open and hides hook rows: the
// check then reports them.
func (f fence) closedBy(line string) bool {
	rest := strings.TrimLeft(line, " ")
	if len(line)-len(rest)-f.content > 3 || rest == "" || rest[0] != f.run[0] {
		return false
	}
	n := runLen(rest, 0)
	return n >= len(f.run) && strings.TrimSpace(rest[n:]) == ""
}

// listItems appends to items, the content columns of the open list items, the
// content column of each list item that line starts, and returns line with its
// list markers blanked to spaces. A marker is -, + or *, or one to nine digits
// and . or ), then a space or the end of the line. The item's content starts
// after the spaces that follow the marker, or one space after it when they
// are five or more or end the line. As in CommonMark, a thematic break such as
// * * * or - - - is not a list item, so listItems stops at one. When the line
// would continue paragraph text (inParagraph), its first marker starts an
// item only if text follows it and, for an ordered marker, its number is 1.
func listItems(items []int, line string, inParagraph bool) ([]int, string) {
	col := len(line) - len(strings.TrimLeft(line, " "))
	for !thematicBreak(line[col:]) {
		end := col
		switch {
		case end < len(line) && strings.IndexByte("-+*", line[end]) >= 0:
			end++
		default:
			for end < len(line) && end-col < 9 && line[end] >= '0' && line[end] <= '9' {
				end++
			}
			if end == col || end == len(line) || (line[end] != '.' && line[end] != ')') ||
				(inParagraph && strings.TrimLeft(line[col:end], "0") != "1") {
				return items, line
			}
			end++
		}
		if end < len(line) && line[end] != ' ' {
			return items, line
		}
		after := len(line) - len(strings.TrimLeft(line[end:], " ")) - end
		if inParagraph && end+after == len(line) {
			return items, line
		}
		line = line[:col] + strings.Repeat(" ", end-col) + line[end:]
		if after > 4 || end+after == len(line) {
			return append(items, end+1), line
		}
		items = append(items, end+after)
		col = end + after
		inParagraph = false
	}
	return items, line
}

// paragraphText reports whether blanked, a non-blank line with its list
// markers blanked, is paragraph text in the list item whose content starts at
// col, given whether the line before it was paragraph text there
// (inParagraph). Indented code, a thematic break, an ATX heading, a setext
// underline (a line of - or = under paragraph text) and a block quote line are
// not.
func paragraphText(blanked string, col int, inParagraph bool) bool {
	t := strings.TrimRight(strings.TrimLeft(blanked, " "), " \t")
	if t == "" {
		return false
	}
	if len(blanked)-len(strings.TrimLeft(blanked, " "))-col > 3 {
		return inParagraph
	}
	hashes := len(t) - len(strings.TrimLeft(t, "#"))
	switch {
	case thematicBreak(t), t[0] == '>':
		return false
	case hashes >= 1 && hashes <= 6 && (hashes == len(t) || t[hashes] == ' ' || t[hashes] == '\t'):
		return false
	case inParagraph && (t[0] == '-' || t[0] == '=') && strings.Trim(t, t[:1]) == "":
		return false
	}
	return true
}

// htmlBlock is an HTML block that CommonMark starts at a line: open up to the
// first line that holds one of ends, or with no ends, up to a blank line. Its
// lines are not paragraph text.
type htmlBlock struct {
	open bool
	ends []string
}

// htmlBlockTags are the tag names that start an HTML block at any line
// (CommonMark's start condition 6, in GitHub's list).
var htmlBlockTags = map[string]bool{}

func init() {
	for _, tag := range strings.Fields(`address article aside base basefont blockquote
		body caption center col colgroup dd details dialog dir div dl dt fieldset
		figcaption figure footer form frame frameset h1 h2 h3 h4 h5 h6 head header
		hr html iframe legend li link main menu menuitem nav noframes ol optgroup
		option p param section source summary table tbody td tfoot th thead title
		tr track ul`) {
		htmlBlockTags[tag] = true
	}
}

// htmlStart returns the HTML block that blanked, a non-blank line with its
// list markers blanked, starts in the list item whose content starts at col,
// with open false when it starts none. As in GitHub's Markdown, a comment,
// <?, <![CDATA[, <! and a letter, a script, pre, style or textarea tag and a
// block tag such as div start one at any line. A line that is one other tag
// starts one only where it would not continue paragraph text (inParagraph);
// this tool reads a line as one tag when it starts with < and a tag name,
// ends with > and holds no other <.
func htmlStart(blanked string, col int, inParagraph bool) htmlBlock {
	t := strings.TrimLeft(blanked, " ")
	if len(blanked)-len(t)-col > 3 || !strings.HasPrefix(t, "<") {
		return htmlBlock{}
	}
	switch {
	case strings.HasPrefix(t, "<!--"):
		return htmlBlock{open: true, ends: []string{"-->"}}
	case strings.HasPrefix(t, "<?"):
		return htmlBlock{open: true, ends: []string{"?>"}}
	case strings.HasPrefix(t, "<![CDATA["):
		return htmlBlock{open: true, ends: []string{"]]>"}}
	case len(t) > 2 && t[1] == '!' && asciiLetter(t[2]):
		return htmlBlock{open: true, ends: []string{">"}}
	}
	start := 1
	if strings.HasPrefix(t, "</") {
		start = 2
	}
	end := start
	for end < len(t) && (asciiLetter(t[end]) || (end > start && (t[end] == '-' || (t[end] >= '0' && t[end] <= '9')))) {
		end++
	}
	if end == start {
		return htmlBlock{}
	}
	name, after := strings.ToLower(t[start:end]), t[end:]
	ends := after == "" || after[0] == ' ' || after[0] == '\t' || after[0] == '>'
	switch {
	case start == 1 && ends && (name == "script" || name == "pre" || name == "style" || name == "textarea"):
		return htmlBlock{open: true, ends: []string{"</script>", "</pre>", "</style>", "</textarea>"}}
	case htmlBlockTags[name] && (ends || strings.HasPrefix(after, "/>")):
		return htmlBlock{open: true}
	case !inParagraph && strings.HasSuffix(strings.TrimRight(t, " \t"), ">") && strings.Count(t, "<") == 1:
		return htmlBlock{open: true}
	}
	return htmlBlock{}
}

// closedBy reports whether line ends the HTML block: it holds one of b.ends,
// in any letter case.
func (b htmlBlock) closedBy(line string) bool {
	line = strings.ToLower(line)
	for _, end := range b.ends {
		if strings.Contains(line, end) {
			return true
		}
	}
	return false
}

// asciiLetter reports whether c is an ASCII letter.
func asciiLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// thematicBreak reports whether s is a thematic break: three or more of one
// of -, * or _, with only spaces or tabs between and after them.
func thematicBreak(s string) bool {
	s = strings.TrimRight(s, " \t")
	if s == "" || strings.IndexByte("-*_", s[0]) < 0 {
		return false
	}
	return strings.Count(s, s[:1]) >= 3 && strings.Trim(s, s[:1]+" \t") == ""
}

// tableCells splits a Markdown table row into its cells, with or without its
// outer pipes; nil for a line with no pipe. As in GitHub's tables, an escaped
// pipe (\|) is cell content, also inside a code span, and an unescaped pipe
// ends the cell, also inside a code span.
func tableCells(line string) []string {
	line = strings.TrimSpace(line)
	var cells []string
	var cell strings.Builder
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\' && i+1 < len(line) && line[i+1] == '|':
			cell.WriteByte('|')
			i++
		case line[i] == '|':
			cells = append(cells, cell.String())
			cell.Reset()
		default:
			cell.WriteByte(line[i])
		}
	}
	if cells == nil {
		return nil
	}
	cells = append(cells, cell.String())
	if strings.HasPrefix(line, "|") {
		cells = cells[1:]
	}
	if len(cells) > 1 && strings.HasSuffix(line, "|") && !strings.HasSuffix(line, `\|`) {
		cells = cells[:len(cells)-1]
	}
	return cells
}

// isDelimiterRow reports whether each cell is dashes with optional alignment colons.
func isDelimiterRow(cells []string) bool {
	for _, cell := range cells {
		dashes := strings.Trim(strings.TrimSpace(cell), ":")
		if dashes == "" || strings.Trim(dashes, "-") != "" {
			return false
		}
	}
	return true
}

// segment is a run of a table cell's text: a code span's content or the text between spans.
type segment struct {
	text string
	code bool
}

// inline splits text into code spans and the text between them. As in
// CommonMark, a backslash-escaped backtick outside a code span is text, a code
// span opens with a run of backticks and closes at the next run of the same
// length, a run with no match is text, and one space is stripped from each end
// of content that has a space at both ends.
func inline(text string) []segment {
	var segs []segment
	plain := 0
	for i := 0; i < len(text); {
		if text[i] == '\\' {
			i += 2
			continue
		}
		if text[i] != '`' {
			i++
			continue
		}
		open := runLen(text, i)
		end := -1
		for j := i + open; j < len(text); {
			if text[j] != '`' {
				j++
				continue
			}
			n := runLen(text, j)
			if n == open {
				end = j
				break
			}
			j += n
		}
		if end < 0 {
			i += open
			continue
		}
		if plain < i {
			segs = append(segs, segment{text: text[plain:i]})
		}
		content := text[i+open : end]
		if len(content) > 2 && content[0] == ' ' && content[len(content)-1] == ' ' && strings.Trim(content, " ") != "" {
			content = content[1 : len(content)-1]
		}
		segs = append(segs, segment{text: content, code: true})
		i = end + open
		plain = i
	}
	if plain < len(text) {
		segs = append(segs, segment{text: text[plain:]})
	}
	return segs
}

// runLen is the length of the run of text[i]'s byte that starts at i.
func runLen(text string, i int) int {
	n := 1
	for i+n < len(text) && text[i+n] == text[i] {
		n++
	}
	return n
}

// codeSpans returns the content of each code span in text.
func codeSpans(text string) []string {
	var spans []string
	for _, s := range inline(text) {
		if s.code {
			spans = append(spans, s.text)
		}
	}
	return spans
}

// holderNames returns the code spans of each list in cell that ends in a
// colon, with or without a space before it: `Func`: or `A`, `B` and `C`:. The
// list's items are joined by a comma, "and" or both; other text ends the list.
// After a colon, code spans up to the next period are not names.
func holderNames(cell string) []string {
	var names, list []string
	afterColon := false
	for _, s := range inline(cell) {
		sep := strings.TrimSpace(s.text)
		switch {
		case afterColon:
			afterColon = s.code || !strings.Contains(s.text, ".")
		case s.code:
			list = append(list, s.text)
		case strings.HasPrefix(sep, ":"):
			names = append(names, list...)
			list = nil
			afterColon = !strings.Contains(sep, ".")
		case sep != "," && sep != "and" && sep != ", and":
			list = nil
		}
	}
	return names
}

// unhooked returns the files with fork lines that have no hook row, and the
// function keys with fork lines whose name, Recv.Func or Func, no row of
// their file gives.
func unhooked(now counts, files []string, rows map[string]map[string]bool) (noRow, unnamed []string) {
	for _, f := range files {
		if rows[f] == nil {
			noRow = append(noRow, f)
		}
	}
	for _, key := range sortedKeys(now) {
		path, fn, isFunc := strings.Cut(key, ":")
		if !isFunc {
			continue
		}
		method := fn
		if _, m, isMethod := strings.Cut(fn, "."); isMethod {
			method = m
		}
		if !rows[path][fn] && !rows[path][method] {
			unnamed = append(unnamed, key)
		}
	}
	return noRow, unnamed
}

func readBudget(path string) (counts, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := counts{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r") // a Windows checkout with core.autocrlf; -write writes LF
		if line == "" {
			continue
		}
		key, num, ok := strings.Cut(line, "\t")
		n, errAtoi := strconv.Atoi(num)
		if !ok || errAtoi != nil {
			return nil, fmt.Errorf("%s:%d: want key<TAB>count, got %q", path, i+1, line)
		}
		if _, dup := c[key]; dup {
			return nil, fmt.Errorf("%s:%d: key %s appears twice", path, i+1, key)
		}
		c[key] = n
	}
	return c, nil
}

func formatBudget(c counts) string {
	var b strings.Builder
	for _, k := range sortedKeys(c) {
		fmt.Fprintf(&b, "%s\t%d\n", k, c[k])
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

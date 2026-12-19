package main

import (
	"bytes"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const baseGo = `package p

// Old is removed by the fork.
func Old() {}

func Keep() int {
	return 1
}

type T[K any] struct{}

func (t *T[K]) M() {
	_ = t
}

var v = 1
`

const headGo = `package p

func Keep() int {
	x := 2
	return x
}

type T[K any] struct{}

func (t *T[K]) M() {
	_ = t
	println()
}

var v = 2

// New is added by the fork.
func New() {}
`

// forkDiff is git's -U0 diff from the base tree (p.go = baseGo, README.md,
// gone.txt) to the fork tree (p.go = headGo, README.md changed, gone.txt
// deleted, fork.go added).
const forkDiff = `diff --git a/README.md b/README.md
index 1111111..2222222 100644
--- a/README.md
+++ b/README.md
@@ -2 +2 @@ upstream
-old
+new
diff --git a/fork.go b/fork.go
new file mode 100644
index 0000000..3333333
--- /dev/null
+++ b/fork.go
@@ -0,0 +1,2 @@
+package p
+--- not a header
diff --git a/gone.txt b/gone.txt
deleted file mode 100644
index 4444444..0000000
--- a/gone.txt
+++ /dev/null
@@ -1,2 +0,0 @@
-a
--- b
diff --git a/p.go b/p.go
index 5555555..6666666 100644
--- a/p.go
+++ b/p.go
@@ -3,3 +2,0 @@ package p
-// Old is removed by the fork.
-func Old() {}
-
@@ -7 +4,2 @@ func Keep() int {
-	return 1
+	x := 2
+	return x
@@ -13,0 +12 @@ func (t *T[K]) M() {
+	println()
@@ -16 +15,4 @@ func (t *T[K]) M() {
-var v = 1
+var v = 2
+
+// New is added by the fork.
+func New() {}
`

// wantCounts is the fork's footprint in forkDiff, counted by hand: removed
// lines belong to base functions, added lines to HEAD functions, and the blank
// lines and var v to p.go alone.
var wantCounts = counts{
	"README.md": 2,
	"gone.txt":  2,
	"p.go":      12,
	"p.go:Old":  2,
	"p.go:Keep": 3,
	"p.go:T.M":  1,
	"p.go:New":  2,
}

func TestFootprintCountsFilesAndFunctions(t *testing.T) {
	diffs, err := parseDiff(forkDiff)
	if err != nil {
		t.Fatal(err)
	}
	for i := range diffs {
		if diffs[i].path != "p.go" {
			continue
		}
		if diffs[i].baseFuncs, err = funcSpans("p.go", []byte(baseGo)); err != nil {
			t.Fatal(err)
		}
		if diffs[i].headFuncs, err = funcSpans("p.go", []byte(headGo)); err != nil {
			t.Fatal(err)
		}
	}
	if got := footprint(diffs); !maps.Equal(got, wantCounts) {
		t.Errorf("footprint = %v, want %v", got, wantCounts)
	}
}

func TestFuncSpansRejectsBadGo(t *testing.T) {
	if _, err := funcSpans("bad.go", []byte("package p\nfunc {")); err == nil {
		t.Error("funcSpans accepted source that does not parse")
	}
}

const fullBudget = "README.md\t2\ngone.txt\t2\np.go\t12\np.go:Keep\t3\np.go:New\t2\np.go:Old\t2\np.go:T.M\t1\n"

// fullInventory gives each file with fork lines a hook row and names each
// function with fork lines before a colon in its file's rows.
const fullInventory = `# Fork inventory

| Upstream file | Hook |
|---|---|
| ` + "`README.md`" + ` | Docs. |
| ` + "`gone.txt`" + ` | Deleted. |
| ` + "`p.go`" + ` | ` + "`Keep`, `T.M`" + `: fork lines. |
| ` + "`p.go`" + ` | ` + "`Old` and `New`: `New` replaces `Old`" + `. |
`

func TestRun(t *testing.T) {
	repo := forkRepo(t)
	budget := filepath.Join(repo, "budget.tsv")
	inventory := filepath.Join(repo, "inventory.md")
	args := []string{"-upstream", "upstream", "-budget", "budget.tsv", "-inventory", "inventory.md"}

	runWith := func(t *testing.T, budgetText, inventoryText string, extra ...string) (int, string) {
		t.Helper()
		writeFile(t, budget, budgetText)
		writeFile(t, inventory, inventoryText)
		var out, errOut bytes.Buffer
		code := run(repo, append(append([]string{}, args...), extra...), &out, &errOut)
		return code, out.String() + errOut.String()
	}

	t.Run("write rewrites the budget from HEAD", func(t *testing.T) {
		code, out := runWith(t, "stale\t9\n", fullInventory, "-write")
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, out)
		}
		data, err := os.ReadFile(budget)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != fullBudget {
			t.Errorf("budget file:\n%s\nwant:\n%s", data, fullBudget)
		}
	})

	t.Run("at budget passes", func(t *testing.T) {
		code, out := runWith(t, fullBudget, fullInventory)
		if code != 0 || strings.Contains(out, "FAIL") || strings.Contains(out, "note:") {
			t.Errorf("exit %d, want 0 and no FAIL or note:\n%s", code, out)
		}
	})

	t.Run("CRLF budget is read", func(t *testing.T) {
		code, out := runWith(t, strings.ReplaceAll(fullBudget, "\n", "\r\n"), fullInventory)
		if code != 0 || strings.Contains(out, "FAIL") || strings.Contains(out, "note:") {
			t.Errorf("exit %d, want 0 and no FAIL or note:\n%s", code, out)
		}
	})

	t.Run("rise fails", func(t *testing.T) {
		code, out := runWith(t, strings.Replace(fullBudget, "p.go:Keep\t3", "p.go:Keep\t2", 1), fullInventory)
		if code != 1 || !strings.Contains(out, "  p.go:Keep: budget 2, now 3\n") {
			t.Errorf("exit %d, want 1 with the p.go:Keep rise:\n%s", code, out)
		}
	})

	t.Run("new key fails", func(t *testing.T) {
		code, out := runWith(t, strings.Replace(fullBudget, "p.go:New\t2\n", "", 1), fullInventory)
		if code != 1 || !strings.Contains(out, "  p.go:New: budget 0, now 2\n") {
			t.Errorf("exit %d, want 1 with the new key p.go:New:\n%s", code, out)
		}
	})

	t.Run("fall passes with a note", func(t *testing.T) {
		code, out := runWith(t, fullBudget+"removed.go:F\t4\n", fullInventory)
		if code != 0 || strings.Contains(out, "FAIL") ||
			!strings.Contains(out, "lower it with -write") || !strings.Contains(out, "  removed.go:F: budget 4, now 0\n") {
			t.Errorf("exit %d, want 0 with a note to lower removed.go:F:\n%s", code, out)
		}
	})

	const goneRow = "| `gone.txt` | Deleted. |\n"
	const goneTable = "| File | Hook |\n|---|---|\n" + goneRow
	const noRow = "FAIL upstream files with fork lines and no hook row in inventory.md:\n"
	const unnamed = "FAIL functions with fork lines not named in their file's hook rows in inventory.md:\n"
	inventoryCases := []struct {
		name, inventory, want string
	}{
		{
			name:      "file with no row fails",
			inventory: strings.Replace(fullInventory, "| `gone.txt` | Deleted. |\n", "", 1),
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "file named only in prose fails",
			inventory: strings.Replace(fullInventory, "| `gone.txt` | Deleted. |\n", "", 1) + "\n- Fork files: `gone.txt`.\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "function not named in its file's rows fails",
			inventory: strings.Replace(fullInventory, "`Keep`, ", "", 1) + "| `README.md` | `Keep`: hook. |\n",
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "method under another receiver fails",
			inventory: strings.Replace(fullInventory, "`T.M`", "`U.M`", 1),
			want:      unnamed + "  p.go:T.M\n",
		},
		{
			name:      "table without outer pipes passes",
			inventory: withoutOuterPipes(fullInventory),
		},
		{
			name:      "pipe in prose is not a hook row",
			inventory: strings.Replace(fullInventory, "| `gone.txt` | Deleted. |\n", "", 1) + "\n`gone.txt` | deleted.\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "escaped pipe stays in its cell",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`", "for the `a \\|\\| b` guard, `Keep`, `T.M`", 1),
		},
		{
			name:      "unescaped pipe in a code span ends the cell",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`", "`T.M`: x. | `x | Keep`", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "bare method name passes",
			inventory: strings.Replace(fullInventory, "`T.M`", "`M`", 1),
		},
		{
			name:      "names reach every path in a two-path cell",
			inventory: strings.Replace(strings.Replace(fullInventory, "| `p.go` | `Keep`, `T.M`: fork lines. |\n", "", 1), "| `README.md` | Docs. |", "| `README.md`, `p.go` | `Keep`, `T.M`: hooks. |", 1),
		},
		{
			name:      "table in a backtick fence is not hook rows",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n```md\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "table in a tilde fence is not hook rows and the table after it is",
			inventory: "~~~~\n" + goneTable + "~~~\n~~~~\n\n" + strings.Replace(fullInventory, goneRow, "", 1),
			want:      noRow + "  gone.txt\n",
		},
		{
			name: "double-backtick code spans are paths and names",
			inventory: strings.Replace(strings.Replace(fullInventory, "`gone.txt`", "``gone.txt``", 1),
				"`Keep`, `T.M`", "``Keep``, `` `x` ``, ``T.M``", 1),
		},
		{
			name:      "callee after the colon is not a name",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`T.M`: calls `Keep`.", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "name in prose with no colon is not a name",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`println` in `Keep` and `T.M`.", 1),
			want:      unnamed + "  p.go:Keep\n  p.go:T.M\n",
		},
		{
			name:      "table in a fence nested in a list is not hook rows",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n- a\n  - b\n\n    ```\n    " + strings.ReplaceAll(goneTable, "\n", "\n    ") + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "fence line indented four more than its opening does not close it",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n```\n    ```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "fence line indented four does not close a fence indented 1",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n ```\n    ```\n " + strings.ReplaceAll(goneTable, "\n", "\n ") + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "fence line indented four does not close a fence indented 2",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n  ```\n    ```\n  " + strings.ReplaceAll(goneTable, "\n", "\n  ") + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "fence line indented four does not close a fence indented 3",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n   ```\n    ```\n   " + strings.ReplaceAll(goneTable, "\n", "\n   ") + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "fence line at column 0 closes a top-level fence indented 2",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n  ```\n  x\n```\n\n" + goneTable,
		},
		{
			name:      "line less indented than a list item ends the item's fence",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n- a\n  ```\n  x\nb\n\n" + goneTable,
		},
		{
			name: "fence line at column 0 ends a list item's fence and opens a new one",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n- a\n  ```\n  x\n```\n```\n\n- b\n  ```\n  " +
				strings.ReplaceAll(goneTable, "\n", "\n  ") + "```\n",
			want: noRow + "  gone.txt\n",
		},
		{
			name:      "table in a fence indented 2 after the thematic break * * * is not hook rows",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n* * *\n\n  ```\n" + goneTable + "  ```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "table in a fence indented 3 after the thematic break - - - is not hook rows",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n- - -\n\n   ```\n" + goneTable + "   ```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "table in a fence indented 1 after the thematic break *** is not hook rows",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n***\n\n ```\n" + goneTable + " ```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "table in a fence indented 2 after the thematic break ___ is not hook rows",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n___\n\n  ```\n" + goneTable + "  ```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "empty list item ends at a blank line",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n-\n\n  ```\n  x\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "- under paragraph text underlines a heading",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\nHeading\n-\n  ```\n  x\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. does not interrupt paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\ntext\n2. x\n   ```\n   y\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after an HTML comment starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n<!-- Note -->" + "\n2. a\n   ```\n   x\nb\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after a block quote heading starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n> # Note" + "\n2. a\n   ```\n   x\nb\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after a multi-line HTML comment starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n<!--\nNote\n-->" + "\n2. a\n   ```\n   x\nb\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after a lazy continuation line starts the next item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n1. a\nlazy\n2. x\n" + "   ```\n   y\n```\n\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after two lazy continuation lines starts the next item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n1. a\nlazy\nmore\n2. x\n" + "   ```\n   y\n```\n\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. indented to the item after a lazy line continues its paragraph",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n1. a\nlazy\n   2. x\n" + "   ```\n   y\n```\n\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after a block quote starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n> note\n2. x\n" + "   ```\n   y\n```\n\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after a one-line HTML comment starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n<!-- note -->\n2. x\n" + "   ```\n   y\n```\n\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "a lone - after a block quote starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n> note\n-\n" + "  ```\n  y\n```\n\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "text after a one-line HTML comment is paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n<!-- Note -->\ntext" + "\n2. x\n   ```\n   y\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "text after a multi-line HTML comment is paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n<!--\nNote\n-->\ntext" + "\n2. x\n   ```\n   y\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "text after an HTML block that ends at a blank line is paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n<div>\n\ntext" + "\n2. x\n   ```\n   y\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "a lone open tag does not interrupt paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\ntext\n<span>" + "\n2. x\n   ```\n   y\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "2. after a link reference definition continues paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n[ref]: /example" + "\n2. x\n   ```\n   y\n```\n\n```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "1. interrupts paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\ntext\n1. a\n   ```\n   x\nb\n\n" + goneTable,
		},
		{
			name:      "- with text interrupts paragraph text",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\ntext\n- a\n  ```\n  x\nb\n\n" + goneTable,
		},
		{
			name:      "2. after a setext heading = starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\nHeading\n=\n2. a\n   ```\n   x\nb\n\n" + goneTable,
		},
		{
			name:      "2. after an ATX heading starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n## Heading\n2. a\n   ```\n   x\nb\n\n" + goneTable,
		},
		{
			name:      "2. after a table row starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "2. a\n   ```\n   x\nb\n\n" + goneTable,
		},
		{
			name:      "2. after indented code starts a list item",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n    code\n2. a\n   ```\n   x\nb\n\n" + goneTable,
		},
		{
			name:      "1) starts a list item with content at column 3",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n1) a\n   ```\n   x\nb\n\n" + goneTable,
		},
		{
			name:      "fence line indented 3 ends the fence of a 10. item and opens a new one",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n10. a\n    ```\n    x\n   ```\n" + goneTable + "```\n",
			want:      noRow + "  gone.txt\n",
		},
		{
			name:      "five spaces after a marker put the content one space after it",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n-     a\n  ```\n  x\nb\n\n" + goneTable,
		},
		{
			name:      "marker at the end of a line puts the content one space after it",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n-\n  ```\n  x\nb\n\n" + goneTable,
		},
		{
			name:      "fence opened four past the top level ends at a less-indented line",
			inventory: strings.Replace(fullInventory, goneRow, "", 1) + "\n    ```\n    x\nb\n\n" + goneTable,
		},
		{
			name:      "fence line deeper than its opening but at most three spaces closes it",
			inventory: "\n ```\n   ```\n" + fullInventory,
		},
		{
			name:      "fence line indented as its opening closes it",
			inventory: "\n    ```\n    ```\n" + fullInventory,
		},
		{
			name:      "space before the colon names the list",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`Keep`, `T.M` : fork lines.", 1),
		},
		{
			name:      "bold holder names nothing",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`T.M`: x. **`Keep`**: y.", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "list joined by or names only the last span",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`Keep` or `T.M`: fork lines.", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "list joined by a slash names only the last span",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`Keep`/`T.M`: fork lines.", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "holder with a parenthesis names nothing",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`T.M`: x. `Keep` (`p.go`): y.", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "list after a colon in the same sentence is not a name",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`T.M`: `Keep` and `x`: y.", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
		{
			name:      "list after the colon's sentence ends is a name",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`T.M`: calls `x`. `Keep`: y.", 1),
		},
		{
			name:      "escaped backtick does not open a code span",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`T.M`: reads a \\` in x. `Keep`: y.", 1),
		},
		{
			name:      "escaped backticks around a holder name nothing",
			inventory: strings.Replace(fullInventory, "`Keep`, `T.M`: fork lines.", "`T.M`: x. \\`Keep\\`: y.", 1),
			want:      unnamed + "  p.go:Keep\n",
		},
	}
	for _, tc := range inventoryCases {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runWith(t, fullBudget, tc.inventory)
			if tc.want == "" {
				if code != 0 || strings.Contains(out, "FAIL") {
					t.Errorf("exit %d, want 0 and no FAIL:\n%s", code, out)
				}
				return
			}
			if code != 1 || !strings.Contains(out, tc.want) || strings.Count(out, "FAIL") != 1 {
				t.Errorf("exit %d, want 1 and only:\n%s\ngot:\n%s", code, tc.want, out)
			}
		})
	}

	gitT(t, repo, "remote", "add", "origin", "https://example.invalid/fork.git")
	refCases := []struct {
		ref, hint, absent string
	}{
		{ref: "upstream/main", hint: "`git remote add upstream https://github.com/router-for-me/CLIProxyAPI.git` then `git fetch upstream main`, or pass -upstream <ref>", absent: "origin"},
		{ref: "origin/dev", hint: "Fetch it with `git fetch origin dev`", absent: "git remote add"},
		{ref: "upstream/dev", hint: "`git remote add upstream https://github.com/router-for-me/CLIProxyAPI.git` then `git fetch upstream dev`", absent: "main"},
		{ref: "upstream/main~1", hint: "then `git fetch upstream main`,", absent: "fetch upstream main~1"},
		{ref: "nosuch", hint: "Fetch it, or pass -upstream <ref>", absent: "git "},
	}
	for _, tc := range refCases {
		t.Run("missing ref "+tc.ref+" gets its own hint", func(t *testing.T) {
			writeFile(t, budget, fullBudget)
			writeFile(t, inventory, fullInventory)
			flags := []string{"-budget", "budget.tsv", "-inventory", "inventory.md"}
			if tc.ref != "upstream/main" { // the default, so its row runs without -upstream
				flags = append(flags, "-upstream", tc.ref)
			}
			var out, errOut bytes.Buffer
			code := run(repo, flags, &out, &errOut)
			msg := errOut.String()
			if code != 2 || !strings.Contains(msg, "upstream ref "+tc.ref+" does not resolve") ||
				!strings.Contains(msg, tc.hint) || strings.Contains(msg, tc.absent) {
				t.Errorf("exit %d, want 2 with %q and no %q:\n%s%s", code, tc.hint, tc.absent, out.String(), msg)
			}
		})
	}

	t.Run("missing inventory is an error", func(t *testing.T) {
		writeFile(t, budget, fullBudget)
		if err := os.Remove(inventory); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		if code := run(repo, args, &out, &errOut); code != 2 {
			t.Errorf("exit %d, want 2:\n%s%s", code, out.String(), errOut.String())
		}
	})
}

func TestMissingRefKeepsItsMessageWhenGitRemoteFails(t *testing.T) {
	_, _, err := measure(t.TempDir(), "upstream/main")
	if err == nil || !strings.Contains(err.Error(), "upstream ref upstream/main does not resolve") ||
		!strings.Contains(err.Error(), "Fetch it, or pass -upstream <ref>") {
		t.Errorf("measure outside a repository: %v, want the does-not-resolve message with the plain hint", err)
	}
}

// forkRepo builds a repository whose branch upstream holds the base tree of
// forkDiff and whose HEAD is one fork commit on top of it.
func forkRepo(t *testing.T) string {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	repo := t.TempDir()
	gitT(t, repo, "init", "-q")
	writeFile(t, filepath.Join(repo, "p.go"), baseGo)
	writeFile(t, filepath.Join(repo, "README.md"), "upstream\nold\n")
	writeFile(t, filepath.Join(repo, "gone.txt"), "a\n-- b\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "base")
	gitT(t, repo, "branch", "upstream")
	writeFile(t, filepath.Join(repo, "p.go"), headGo)
	writeFile(t, filepath.Join(repo, "README.md"), "upstream\nnew\n")
	writeFile(t, filepath.Join(repo, "fork.go"), "package p\n--- not a header\n")
	gitT(t, repo, "rm", "-q", "gone.txt")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "fork")
	return repo
}

func gitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// withoutOuterPipes drops the leading and trailing pipe of each table line.
func withoutOuterPipes(markdown string) string {
	lines := strings.Split(markdown, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "|") && strings.HasSuffix(line, "|") {
			lines[i] = strings.TrimSpace(line[1 : len(line)-1])
		}
	}
	return strings.Join(lines, "\n")
}

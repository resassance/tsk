package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Sanjays2402/tsk/internal/model"
	"github.com/Sanjays2402/tsk/internal/store"
)

func writeImportFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loadImportTasks(t *testing.T, dir string) []model.Task {
	t.Helper()
	s, err := store.Load(filepath.Join(dir, ".tsk.md"))
	if err != nil {
		t.Fatal(err)
	}
	return s.Tasks
}

func TestImportExportRoundTrip(t *testing.T) {
	// Non-sequential source IDs, a forward reference, and every exported
	// task field, using the same markdown parser as the CLI.
	const source = "# My tasks\n\n" +
		"- [ ] Review résumé <!-- id:30 prio:urgent due:2027-01-03 wait:2027-01-01 tags:dev,work created:2026-12-31T09:00:00+05:00 started:2026-12-31T10:00:00+05:00 pin:true depends:10 -->\n" +
		"      First line\n      \n      Second line\n" +
		"- [x] Draft <!-- id:10 prio:low created:2026-12-30T12:00:00Z completed:2026-12-31T12:00:00Z -->\n"

	for _, format := range []string{"json", "jsonl"} {
		t.Run(format, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			writeImportFile(t, filepath.Join(src, ".tsk.md"), source)
			backup, _, err := runCmd(t, src, "export", "--format", format)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "backup."+format)
			writeImportFile(t, file, backup)
			if _, _, err := runCmd(t, dst, "import", file); err != nil {
				t.Fatalf("import: %v", err)
			}

			want := loadImportTasks(t, src)
			want[0].ID, want[1].ID = 1, 2
			want[0].DependsOn = []int{2}
			got := loadImportTasks(t, dst)
			// Compare export representations: time.Time can use distinct
			// location pointers that represent exactly the same instant.
			wantJSON, _ := json.Marshal(want)
			gotJSON, _ := json.Marshal(got)
			if !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("restored fields differ\ngot  %s\nwant %s", gotJSON, wantJSON)
			}
		})
	}
}

func TestImportMergesAndSkipsExternalDependencies(t *testing.T) {
	for _, format := range []string{"json", "jsonl"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ".tsk.md")
			const existing = "# Keep this heading\n\n- [x] Existing <!-- id:42 prio:high created:2026-12-31T12:00:00Z -->\n"
			writeImportFile(t, path, existing)
			before := loadImportTasks(t, dir)
			const first = `{"ID":7,"Title":"imported","DependsOn":[19,42,999]}`
			const second = `{"ID":19,"Title":"prerequisite","Done":true}`
			data := "[" + first + "," + second + "]"
			if format == "jsonl" {
				data = first + "\n" + second + "\n"
			}
			file := filepath.Join(t.TempDir(), "backup")
			writeImportFile(t, file, data)
			out, _, err := runCmd(t, dir, "import", "--format", format, file)
			if err != nil {
				t.Fatal(err)
			}
			tasks := loadImportTasks(t, dir)
			if len(tasks) != 3 || !reflect.DeepEqual(tasks[0], before[0]) {
				t.Fatalf("existing tasks modified: %+v", tasks)
			}
			if tasks[1].ID != 43 || tasks[2].ID != 44 ||
				!reflect.DeepEqual(tasks[1].DependsOn, []int{44}) {
				t.Fatalf("wrong remapping: %+v", tasks)
			}
			if !strings.Contains(out, "1 remapped") || !strings.Contains(out, "2 skipped") {
				t.Fatalf("missing dependency summary: %q", out)
			}
			if got := readFile(t, path); !strings.HasPrefix(got, existing) {
				t.Fatalf("existing markdown modified: %s", got)
			}
			if got := readFile(t, path+".bak"); got != existing {
				t.Fatal("normal undo snapshot does not contain original store")
			}
		})
	}
}

func TestImportDryRunAndInvalidInputAreAtomic(t *testing.T) {
	tests := []struct {
		name, input string
		args        []string
		errContains string
	}{
		{"dry-run", `[{"ID":1,"Title":"new"}]`, []string{"--dry-run"}, ""},
		{"malformed later JSONL", "{\"ID\":1,\"Title\":\"new\"}\n{", nil, "line 2"},
		{"malformed array", `[{"ID":1,"Title":"new"},`, nil, "JSON"},
		{"missing title", `[{"ID":1,"Title":"new"},{"ID":2}]`, nil, "title"},
		{"null record", `[null]`, nil, "task 1"},
		{"wrong ID type", `[{"ID":"no","Title":"new"}]`, nil, "ID"},
		{"missing ID", `[{"Title":"new"}]`, nil, "ID"},
		{"duplicate ID", `[{"ID":1,"Title":"a"},{"ID":1,"Title":"b"}]`, nil, "duplicate"},
		{"invalid priority", `[{"ID":1,"Title":"new","Priority":40}]`, nil, "priority"},
		{"multiline title", `[{"ID":1,"Title":"foo\n- [ ] forged"}]`, nil, "title"},
		{"unsafe tag", `[{"ID":1,"Title":"new","Tags":["tag\nid:42"]}]`, nil, "tag"},
		{"unsupported format", "[]", []string{"--format", "csv"}, "format"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ".tsk.md")
			const existing = "# Existing\n- [ ] Keep me <!-- id:5 prio:low -->\n"
			writeImportFile(t, path, existing)
			writeImportFile(t, path+".bak", "previous backup\n")
			file := filepath.Join(t.TempDir(), "backup")
			writeImportFile(t, file, tc.input)
			args := append([]string{"import"}, tc.args...)
			args = append(args, file)
			out, _, err := runCmd(t, dir, args...)
			if tc.errContains == "" {
				if err != nil || !strings.Contains(out, "would import 1") {
					t.Fatalf("dry-run: %q, %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
			}
			if readFile(t, path) != existing || readFile(t, path+".bak") != "previous backup\n" {
				t.Fatal("store or undo snapshot changed")
			}
		})
	}
}

func TestImportStdin(t *testing.T) {
	for _, args := range [][]string{{"import"}, {"import", "-", "--format", "jsonl"}} {
		dir := t.TempDir()
		root := NewRoot()
		root.SetIn(strings.NewReader("{\"ID\":5,\"Title\":\"from stdin\"}\n"))
		root.SetOut(new(bytes.Buffer))
		root.SetErr(new(bytes.Buffer))
		root.SetArgs(append([]string{"--file", filepath.Join(dir, ".tsk.md")}, args...))
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		tasks := loadImportTasks(t, dir)
		if len(tasks) != 1 || tasks[0].ID != 1 || tasks[0].Title != "from stdin" {
			t.Fatalf("stdin import: %+v", tasks)
		}
	}
}

func TestImportEmptyExportsDoNotWrite(t *testing.T) {
	for _, format := range []string{"json", "jsonl"} {
		t.Run(format, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			writeImportFile(t, filepath.Join(src, ".tsk.md"), "# Empty\n")
			data, _, err := runCmd(t, src, "export", "--format", format)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "backup")
			writeImportFile(t, file, data)
			if _, _, err := runCmd(t, dst, "import", file); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dst, ".tsk.md")); !os.IsNotExist(err) {
				t.Fatalf("empty import unexpectedly created destination: %v", err)
			}
		})
	}
}

func TestImportHandEditedTasksWithoutAssignedIDs(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeImportFile(t, filepath.Join(src, ".tsk.md"), "- [ ] First\n- [ ] Second\n- [ ] Third <!-- id:9 -->\n")
	data, _, err := runCmd(t, src, "export", "--json")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "backup.json")
	writeImportFile(t, file, data)
	if _, _, err := runCmd(t, dst, "import", file); err != nil {
		t.Fatal(err)
	}
	tasks := loadImportTasks(t, dst)
	if len(tasks) != 3 {
		t.Fatalf("restored %d tasks, want 3", len(tasks))
	}
	for i, want := range []string{"First", "Second", "Third"} {
		if tasks[i].ID != i+1 || tasks[i].Title != want {
			t.Fatalf("task %d: %+v", i+1, tasks[i])
		}
	}
}

func TestImportRejectsTasksThatCannotRoundTripThroughMarkdown(t *testing.T) {
	for _, task := range []model.Task{
		{ID: 1, Title: strings.Repeat("a", 1024*1024)},
		{ID: 1, Title: "task", Notes: "trailing whitespace "},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, ".tsk.md")
		const existing = "- [ ] Keep me <!-- id:42 prio:medium -->\n"
		writeImportFile(t, path, existing)
		data, err := json.Marshal([]model.Task{task})
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "backup")
		writeImportFile(t, file, string(data))
		for _, args := range [][]string{{"import", "--dry-run", file}, {"import", file}} {
			if _, _, err := runCmd(t, dir, args...); err == nil {
				t.Fatalf("import accepted task that does not round-trip through markdown")
			}
			if got := readFile(t, path); got != existing {
				t.Fatal("invalid import changed the store")
			}
			if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
				t.Fatalf("invalid import changed undo snapshot: %v", err)
			}
		}
	}
}

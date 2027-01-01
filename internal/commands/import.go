package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Sanjays2402/tsk/internal/model"
	"github.com/Sanjays2402/tsk/internal/store"
	"github.com/spf13/cobra"
)

func newImportCmd() *cobra.Command {
	var format string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "import [file]",
		Short: "Append tasks from a JSON or JSONL export",
		Long: `Append tasks from a JSON or JSONL export to the active markdown store.

Read a file or use - (or omit the filename) to read stdin. Format is
auto-detected unless --format json|jsonl is specified. Imported tasks
get new IDs, with dependencies between imported tasks remapped to the
new IDs. Dependencies outside the import are skipped and counted.
No tasks are written if validation fails; use --dry-run to preview.

Examples:
  tsk import backup.json
  tsk import backup.jsonl --dry-run
  tsk import - < backup.json
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := readImportInput(args, cmd.InOrStdin())
			if err != nil {
				return err
			}
			tasks, err := parseImport(data, format)
			if err != nil {
				return err
			}
			s, err := resolveStore(cmd, false)
			if err != nil {
				return err
			}
			maxID := 0
			for _, task := range s.Tasks {
				if task.ID > maxID {
					maxID = task.ID
				}
			}
			remapped, skipped, err := remapImportIDs(tasks, maxID)
			if err != nil {
				return err
			}
			for _, task := range tasks {
				if err := store.ValidateTaskEncoding(task); err != nil {
					return usageErrorf("import: task %d: %v", task.ID, err)
				}
			}
			verb := "imported"
			if dryRun {
				verb = "would import"
			} else if len(tasks) > 0 {
				// Preserve Created, including its zero value from hand-edited
				// stores, rather than letting Store.Add set a new timestamp.
				s.Tasks = append(s.Tasks, tasks...)
				if err := s.Save(); err != nil {
					return err
				}
			}
			pf(cmd.OutOrStdout(), "%s %d task(s) (%d remapped, %d skipped dependencies)\n", verb, len(tasks), remapped, skipped)
			return nil
		},
	}
	cmd.Flags().StringVarP(&format, "format", "f", "", "input format: json or jsonl (default: auto-detect)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "validate and summarize without writing")
	return cmd
}

func readImportInput(args []string, stdin io.Reader) ([]byte, error) {
	if len(args) == 0 || args[0] == "-" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		return data, nil
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return nil, fmt.Errorf("read import file: %w", err)
	}
	return data, nil
}

func parseImport(data []byte, format string) ([]model.Task, error) {
	if !utf8.Valid(data) {
		return nil, usageErrorf("import: input is not valid UTF-8")
	}
	format = strings.ToLower(strings.TrimSpace(format))
	trimmed := bytes.TrimSpace(data)
	if format == "" {
		format = "jsonl"
		if bytes.HasPrefix(trimmed, []byte("[")) || bytes.Equal(trimmed, []byte("null")) {
			format = "json"
		}
	}
	var tasks []model.Task
	switch format {
	case "json":
		// A nil task slice is exported as JSON null for an empty store.
		var records []json.RawMessage
		if err := json.Unmarshal(trimmed, &records); err != nil {
			return nil, usageErrorf("import: invalid JSON array: %v", err)
		}
		for i, record := range records {
			task, err := parseImportTask(record, fmt.Sprintf("task %d", i+1))
			if err != nil {
				return nil, err
			}
			tasks = append(tasks, task)
		}
	case "jsonl":
		for i, line := range bytes.Split(data, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			task, err := parseImportTask(line, fmt.Sprintf("line %d", i+1))
			if err != nil {
				return nil, err
			}
			tasks = append(tasks, task)
		}
	default:
		return nil, usageErrorf("import: unknown format %q (want json or jsonl)", format)
	}
	return tasks, nil
}

func parseImportTask(data []byte, where string) (model.Task, error) {
	// The explicit ID field distinguishes a missing value from a zero
	// ID exported from a manually edited, not-yet-saved markdown task.
	var record struct {
		model.Task
		ID *int
	}
	record.Priority = model.PriorityMedium
	if err := json.Unmarshal(data, &record); err != nil {
		return record.Task, usageErrorf("import: %s: invalid JSON task: %v", where, err)
	}
	task := record.Task
	if record.ID == nil || *record.ID < 0 {
		return task, usageErrorf("import: %s: ID must be a non-negative integer", where)
	}
	task.ID = *record.ID
	if task.Title == "" || task.Title != strings.TrimSpace(task.Title) ||
		strings.ContainsAny(task.Title, "\r\n") || strings.Contains(task.Title, "<!--") {
		return task, usageErrorf("import: %s: title must be non-empty and fit on one markdown task line", where)
	}
	if task.Priority < model.PriorityLow || task.Priority > model.PriorityUrgent {
		return task, usageErrorf("import: %s: invalid priority %d", where, task.Priority)
	}
	// A comma or whitespace in a tag cannot round-trip through the
	// markdown metadata. Reject it instead of silently changing the task.
	for _, tag := range task.Tags {
		if tag == "" || strings.Contains(tag, ",") || strings.IndexFunc(tag, unicode.IsSpace) != -1 {
			return task, usageErrorf("import: %s: invalid tag %q", where, tag)
		}
	}
	task.NormalizeTags()
	return task, nil
}

func remapImportIDs(tasks []model.Task, maxID int) (remapped, skipped int, err error) {
	if len(tasks) > math.MaxInt-maxID {
		return 0, 0, usageErrorf("import: not enough task IDs remain")
	}
	ids := make(map[int]int, len(tasks))
	for i, task := range tasks {
		if task.ID == 0 {
			// Unassigned tasks have no dependency target in the source.
			continue
		}
		if _, exists := ids[task.ID]; exists {
			return 0, 0, usageErrorf("import: duplicate task ID %d", task.ID)
		}
		ids[task.ID] = maxID + i + 1
	}
	// Build the complete map before remapping any dependency, so forward
	// references work and old IDs cannot be confused with destination IDs.
	for i := range tasks {
		task := &tasks[i]
		task.ID = maxID + i + 1
		var deps []int
		seen := make(map[int]bool, len(task.DependsOn))
		for _, old := range task.DependsOn {
			id, exists := ids[old]
			if !exists {
				skipped++
				continue
			}
			if !seen[id] {
				deps = append(deps, id)
				seen[id] = true
				remapped++
			}
		}
		task.DependsOn = deps
	}
	return remapped, skipped, nil
}

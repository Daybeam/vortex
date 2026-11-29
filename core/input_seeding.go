package core

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/daybeam/vortex/schemas"
)

// seedTaskInputs copies declared input directories into the task workspace
// before the DAG starts executing. For each step with a non-empty InputDir,
// the directory {workspaceRoot}/{inputDir} is recursively copied to
// {outputBase}/{taskID}/workspace/{inputDir}.
//
// When workspaceRoot is empty or inputDir is empty for all steps, this is
// a no-op (backward compatible).
func (s *DirectedEngine) seedTaskInputs(graph *schemas.TaskGraph, outputBase string) error {
	if graph.WorkspaceRoot == "" {
		return nil
	}

	hasInputDir := false
	for _, step := range graph.Steps {
		if step.InputDir != "" {
			hasInputDir = true
			break
		}
	}
	if !hasInputDir {
		return nil
	}

	taskWorkspace := filepath.Join(outputBase, graph.TaskID, "workspace")
	if err := os.MkdirAll(taskWorkspace, 0755); err != nil {
		return fmt.Errorf("create task workspace: %w", err)
	}

	for _, step := range graph.Steps {
		if step.InputDir == "" {
			continue
		}
		src, err := safeJoin(graph.WorkspaceRoot, step.InputDir)
		if err != nil {
			return fmt.Errorf("seed input dir %q: %w", step.InputDir, err)
		}
		dst, err := safeJoin(taskWorkspace, step.InputDir)
		if err != nil {
			return fmt.Errorf("seed input dir %q: %w", step.InputDir, err)
		}
		if err := validatePathComponents(graph.WorkspaceRoot, step.InputDir); err != nil {
			return fmt.Errorf("seed input dir %q: %w", step.InputDir, err)
		}
		if err := validatePathComponents(taskWorkspace, step.InputDir); err != nil {
			return fmt.Errorf("seed input dir %q: %w", step.InputDir, err)
		}

		if err := s.seedOneInput(graph, step, src, dst); err != nil {
			return err
		}
	}
	return nil
}

// seedOneInput copies a single input file or directory into the task workspace.
// Extracted from seedTaskInputs so file handles can use defer Close (panic-safe).
func (s *DirectedEngine) seedOneInput(graph *schemas.TaskGraph, step *schemas.Step, src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		s.logger.Log("EventInputSeedSkip", graph.TaskID, step.ID, map[string]any{
			"input_dir": step.InputDir,
			"reason":    err.Error(),
		})
		return nil
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		s.logger.Log("EventInputSeedSkip", graph.TaskID, step.ID, map[string]any{
			"input_dir": step.InputDir,
			"reason":    err.Error(),
		})
		return nil
	}

	if info.IsDir() {
		if err := copyInputDir(src, dst); err != nil {
			return fmt.Errorf("seed input dir %q: %w", step.InputDir, err)
		}
	} else {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("seed input file %q: non-regular file", step.InputDir)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return fmt.Errorf("seed input file %q: %w", step.InputDir, err)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0644); err != nil {
			return fmt.Errorf("seed input file %q: %w", step.InputDir, err)
		}
	}

	s.logger.Log("EventInputSeed", graph.TaskID, step.ID, map[string]any{
		"input_dir": step.InputDir,
		"src":       src,
		"dst":       dst,
	})
	return nil
}

func validatePathComponents(base, rel string) error {
	current := base
	for _, part := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
			return fmt.Errorf("non-regular path is not allowed: %s", current)
		}
	}
	return nil
}

// copyDir follows file links; input seeding must reject them instead.
func copyInputDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("non-regular path is not allowed: %s", path)
			}
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target, err := safeJoin(dst, rel)
		if err != nil {
			return err
		}
		if err := validatePathComponents(dst, rel); err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular path is not allowed: %s", path)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

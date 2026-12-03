package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	maxInlineFileSize = 512 * 1024 // 512KB — larger files must use chunked writes
)

// safeJoinWorkspace validates that relPath stays within baseDir, preventing
// directory traversal attacks. Mirrors core.safeJoin but local to the tools
// package to avoid a cross-package dependency.
func safeJoinWorkspace(baseDir, relPath string) (string, error) {
	cleaned := filepath.Clean(relPath)
	if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) ||
		strings.HasPrefix(cleaned, string(filepath.Separator)) || strings.Contains(relPath, ":") {
		return "", fmt.Errorf("path traversal detected: %s", relPath)
	}
	full := filepath.Join(baseDir, cleaned)
	absBase, _ := filepath.Abs(baseDir)
	absFull, _ := filepath.Abs(full)
	if !strings.HasPrefix(absFull, absBase) {
		return "", fmt.Errorf("path escapes workspace directory: %s", relPath)
	}
	return full, nil
}

// registerPutFileTool registers orchestrator_put_file, a Tier1 tool that
// writes content to the workspace directory. Returns a resource URI
// (orchestrator://workspace/<path>) that can be referenced by other tools.
//
// Design ref: docs/completed/2026-12-02/MCP_PROTOCOL_SURFACE_UPGRADE_PLAN.md §7 P5
func registerPutFileTool(s *server.MCPServer, app *App) {
	tool := mcp.NewTool(
		"orchestrator_put_file",
		mcp.WithDescription("Write content to a file in the workspace. Returns a resource URI (orchestrator://workspace/<path>) for referencing the file in subsequent tool calls. Use base64 encoding for binary content."),
		mcp.WithString("path", mcp.Required(), mcp.Description("Relative path within the workspace directory (e.g. 'data/input.txt')")),
		mcp.WithString("content", mcp.Description("Text content to write. For binary data, use content_base64 instead.")),
		mcp.WithString("content_base64", mcp.Description("Base64-encoded binary content. Use this for non-text files.")),
		mcp.WithBoolean("append", mcp.Description("If true, append to existing file instead of overwriting (default: false)")),
	)
	app.register(s, tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path := strArg(req.Params.Arguments, "path")
		if path == "" {
			return errResult("path is required")
		}
		content := strArg(req.Params.Arguments, "content")
		contentB64 := strArg(req.Params.Arguments, "content_base64")
		appendMode := boolArg(req.Params.Arguments, "append")

		if content == "" && contentB64 == "" {
			return errResult("either content or content_base64 is required")
		}

		wsRoot := app.RootDir
		if wsRoot == "" {
			return errResult("workspace root not configured")
		}
		wsRoot = filepath.Join(wsRoot, "outputs")

		fullPath, err := safeJoinWorkspace(wsRoot, path)
		if err != nil {
			return errResult(err.Error())
		}

		var data []byte
		if contentB64 != "" {
			data, err = base64.StdEncoding.DecodeString(contentB64)
			if err != nil {
				return errResult(fmt.Sprintf("invalid base64 content: %v", err))
			}
		} else {
			data = []byte(content)
		}

		if len(data) > maxInlineFileSize {
			return errResult(fmt.Sprintf("content exceeds %d bytes — use chunked writes (append=true) for large files", maxInlineFileSize))
		}

		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			return errResult(fmt.Sprintf("create directory: %v", err))
		}

		flag := os.O_WRONLY | os.O_CREATE
		if appendMode {
			flag |= os.O_APPEND
		} else {
			flag |= os.O_TRUNC
		}
		f, err := os.OpenFile(fullPath, flag, 0644)
		if err != nil {
			return errResult(fmt.Sprintf("open file: %v", err))
		}
		defer f.Close()

		if _, err := f.Write(data); err != nil {
			return errResult(fmt.Sprintf("write file: %v", err))
		}

		uri := "orchestrator://workspace/" + path
		return jsonOK(map[string]any{
			"path":       path,
			"uri":        uri,
			"bytes_written": len(data),
			"append":      appendMode,
		})
	})
}

// registerWorkspaceResource registers a resource template for reading files
// from the workspace via orchestrator://workspace/<path> URIs.
func registerWorkspaceResource(s *server.MCPServer, app *App) {
	tmpl := mcp.NewResourceTemplate(
		"orchestrator://workspace/{path}",
		"Workspace File",
		mcp.WithTemplateDescription("Read a file from the workspace directory"),
	)
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		if !strings.HasPrefix(uri, "orchestrator://workspace/") {
			return nil, fmt.Errorf("unknown resource URI: %s", uri)
		}
		relPath := strings.TrimPrefix(uri, "orchestrator://workspace/")
		if relPath == "" {
			return nil, fmt.Errorf("invalid workspace file URI: %s", uri)
		}

		wsRoot := app.RootDir
		if wsRoot == "" {
			return nil, fmt.Errorf("workspace root not configured")
		}
		wsRoot = filepath.Join(wsRoot, "outputs")

		fullPath, err := safeJoinWorkspace(wsRoot, relPath)
		if err != nil {
			return nil, err
		}

		data, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("read file: %w", err)
		}

		mimeType := "application/octet-stream"
		if isTextFile(relPath) {
			mimeType = "text/plain"
		}

		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:     uri,
				MIMEType: mimeType,
				Text:    string(data),
			},
		}, nil
	})
}

func boolArg(rawArgs any, key string) bool {
	args, _ := rawArgs.(map[string]any)
	if args == nil {
		return false
	}
	v, ok := args[key]
	if !ok {
		return false
	}
	switch b := v.(type) {
	case bool:
		return b
	case float64:
		return b != 0
	case string:
		return b == "true" || b == "1"
	}
	return false
}

func isTextFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".txt", ".md", ".json", ".yaml", ".yml", ".csv", ".tsv", ".xml",
		".go", ".py", ".js", ".ts", ".sh", ".bat", ".sql", ".html", ".css":
		return true
	}
	return false
}

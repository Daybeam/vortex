package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

type screenshotSender interface {
	SendRequest(context.Context, string, any) (any, error)
}

var errScreenshotTool = errors.New("MCP screenshot tool returned an error")

// vdaState holds the per-turn accumulators the forced visual audit appends to.
type vdaState struct {
	turnAttachments []schemas.Attachment
	captured        []schemas.Attachment
	toolResults     []string
}

// runForcedVisualAudit asks the first bound MCP that exposes a screenshot tool.
// Every attempted capture emits a terminal status; unavailable and failed
// captures are observations too, never evidence that an image was attached.
func (s *Spawner) runForcedVisualAudit(
	ctx context.Context, req *SpawnRequest, bindings []config.MCPBinding,
	needsVerification bool, st *vdaState,
) {
	if !needsVerification {
		return
	}
	for _, b := range bindings {
		mcp := req.Hub.GetMCP(b.MCPID)
		if mcp == nil {
			continue
		}
		toolName := forcedScreenshotTool(mcp.AvailableTools)
		if toolName == "" {
			continue
		}
		cli, err := s.mcpMgr.ensureMCPClient(ctx, mcp, req.TaskID)
		if err != nil {
			s.recordVDACapture(req, "client_error", err.Error(), nil)
			st.toolResults = append(st.toolResults, "System: Automatic verification screenshot could not be captured: "+err.Error())
			return
		}
		s.captureForcedVisualAudit(ctx, cli, req, b.MCPID, toolName, st)
		return
	}
	s.recordVDACapture(req, "unavailable", "no bound MCP exposes capture_screenshot or screenshot", nil)
	st.toolResults = append(st.toolResults, "System: Automatic verification screenshot unavailable: no bound MCP exposes capture_screenshot or screenshot.")
}

func forcedScreenshotTool(available []string) string {
	if containsTool(available, "capture_screenshot") {
		return "capture_screenshot"
	}
	if containsTool(available, "screenshot") {
		return "screenshot"
	}
	return ""
}

// stdio JSON-RPC responses decode into maps rather than schemas.SubagentOutput.
func normalizeScreenshotOutput(value any, outputDir string) (schemas.SubagentOutput, error) {
	switch out := value.(type) {
	case schemas.SubagentOutput:
		return out, nil
	case *schemas.SubagentOutput:
		if out != nil {
			return *out, nil
		}
		return schemas.SubagentOutput{}, fmt.Errorf("unexpected response type %T", value)
	case map[string]any:
		if isError, _ := out["isError"].(bool); isError {
			return schemas.SubagentOutput{}, errScreenshotTool
		}
		if content, ok := out["content"]; ok {
			return decodeMCPImageContent(content, outputDir)
		}
		data, err := json.Marshal(out)
		if err != nil {
			return schemas.SubagentOutput{}, fmt.Errorf("marshal screenshot response: %w", err)
		}
		var decoded schemas.SubagentOutput
		if err := json.Unmarshal(data, &decoded); err != nil {
			return schemas.SubagentOutput{}, fmt.Errorf("decode screenshot response: %w", err)
		}
		return decoded, nil
	default:
		return schemas.SubagentOutput{}, fmt.Errorf("unexpected response type %T", value)
	}
}

func decodeMCPImageContent(content any, outputDir string) (schemas.SubagentOutput, error) {
	data, err := json.Marshal(content)
	if err != nil {
		return schemas.SubagentOutput{}, fmt.Errorf("marshal MCP screenshot content: %w", err)
	}
	var items []struct {
		Type     string `json:"type"`
		Data     string `json:"data"`
		MIMEType string `json:"mimeType"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		return schemas.SubagentOutput{}, fmt.Errorf("decode MCP screenshot content: %w", err)
	}
	var attachments []schemas.Attachment
	for _, item := range items {
		if item.Type != "image" {
			continue
		}
		ext, ok := screenshotExtension(item.MIMEType)
		if !ok {
			return schemas.SubagentOutput{}, fmt.Errorf("unsupported MCP screenshot MIME type %q", item.MIMEType)
		}
		image, err := base64.StdEncoding.DecodeString(item.Data)
		if err != nil || len(image) == 0 {
			return schemas.SubagentOutput{}, fmt.Errorf("decode MCP screenshot base64")
		}
		if outputDir == "" {
			return schemas.SubagentOutput{}, fmt.Errorf("screenshot output directory is not configured")
		}
		if err := os.MkdirAll(outputDir, 0700); err != nil {
			return schemas.SubagentOutput{}, fmt.Errorf("create screenshot output directory: %w", err)
		}
		file, err := os.CreateTemp(outputDir, "screenshot-*"+ext)
		if err != nil {
			return schemas.SubagentOutput{}, fmt.Errorf("create screenshot file: %w", err)
		}
		path := file.Name()
		if _, err := file.Write(image); err != nil {
			file.Close()
			os.Remove(path)
			return schemas.SubagentOutput{}, fmt.Errorf("write screenshot file: %w", err)
		}
		if err := file.Close(); err != nil {
			os.Remove(path)
			return schemas.SubagentOutput{}, fmt.Errorf("close screenshot file: %w", err)
		}
		attachments = append(attachments, schemas.Attachment{MimeType: item.MIMEType, Path: path, Label: "verification screenshot"})
	}
	return schemas.SubagentOutput{Attachments: attachments}, nil
}

func screenshotExtension(mimeType string) (string, bool) {
	switch mimeType {
	case "image/png":
		return ".png", true
	case "image/jpeg", "image/jpg":
		return ".jpg", true
	case "image/webp":
		return ".webp", true
	default:
		return "", false
	}
}

func screenshotOutputDir(base, taskID, stepID string) (string, error) {
	if base == "" {
		return "", nil
	}
	if err := validateID(taskID); err != nil {
		return "", fmt.Errorf("invalid screenshot task ID: %w", err)
	}
	if err := validateID(stepID); err != nil {
		return "", fmt.Errorf("invalid screenshot step ID: %w", err)
	}
	taskDir, err := safeJoin(base, taskID)
	if err != nil {
		return "", fmt.Errorf("invalid screenshot task ID: %w", err)
	}
	stepDir, err := safeJoin(taskDir, stepID)
	if err != nil {
		return "", fmt.Errorf("invalid screenshot step ID: %w", err)
	}
	return filepath.Join(stepDir, "vda"), nil
}

func (s *Spawner) captureForcedVisualAudit(ctx context.Context, cli screenshotSender, req *SpawnRequest, mcpID, toolName string, st *vdaState) {
	screen, err := cli.SendRequest(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": map[string]any{},
	})
	if err != nil {
		s.recordVDACapture(req, "capture_error", err.Error(), nil)
		st.toolResults = append(st.toolResults, "System: Automatic verification screenshot could not be captured: "+err.Error())
		return
	}
	outputDir, err := screenshotOutputDir(s.outputBase, req.TaskID, req.StepID)
	if err != nil {
		s.recordVDACapture(req, "invalid_response", err.Error(), nil)
		st.toolResults = append(st.toolResults, "System: Automatic verification screenshot could not be captured: invalid MCP response.")
		return
	}
	out, err := normalizeScreenshotOutput(screen, outputDir)
	if err != nil {
		status, detail := "invalid_response", "invalid MCP response."
		if errors.Is(err, errScreenshotTool) {
			status, detail = "capture_error", err.Error()
		}
		s.recordVDACapture(req, status, err.Error(), nil)
		st.toolResults = append(st.toolResults, "System: Automatic verification screenshot could not be captured: "+detail)
		return
	}
	refs := make([]map[string]string, 0, len(out.Attachments))
	for _, att := range out.Attachments {
		ref := map[string]string{"mime_type": att.MimeType, "path": att.Path}
		if data, err := os.ReadFile(att.Path); err == nil {
			ref["sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
		} else {
			ref["sha256"] = "unreadable"
		}
		refs = append(refs, ref)
	}
	if len(out.Attachments) == 0 {
		s.recordVDACapture(req, "empty", toolName+" returned no attachments", refs)
		st.toolResults = append(st.toolResults, "System: Automatic verification screenshot could not be captured: no attachment returned.")
		return
	}
	st.turnAttachments = append(st.turnAttachments, out.Attachments...)
	st.captured = append(st.captured, out.Attachments...)
	s.recordVDACapture(req, "captured", "", refs)
	st.toolResults = append(st.toolResults, "System: Automatic verification screenshot captured.")
}

func (s *Spawner) recordVDACapture(req *SpawnRequest, status, reason string, refs []map[string]string) {
	s.logger.Log(obs.EventVDACapture, req.TaskID, req.StepID, map[string]any{
		"capture_status": status,
		"reason":         reason,
		"attachments":    refs,
	})
}

func appendUniqueAttachments(base, extra []schemas.Attachment) []schemas.Attachment {
	seen := make(map[string]struct{}, len(base)+len(extra))
	for _, att := range base {
		seen[att.MimeType+"\x00"+att.Path] = struct{}{}
	}
	for _, att := range extra {
		key := att.MimeType + "\x00" + att.Path
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		base = append(base, att)
	}
	return base
}

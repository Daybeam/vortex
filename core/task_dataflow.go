package core

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/daybeam/vortex/schemas"
)

// P-A of docs/plan/PROCESS_DATAFLOW_BRIDGE.md: the human-face dataflow view.
//
// The machine face (coordination_edges JSON in manifest.json) and this rendered
// face come from the same source — graph.CoordinationEdges — so they cannot
// drift: the file is rendered once at task terminal state and never rewritten
// on non-terminal persists. A task with no handoffs produces no file (nothing
// to draw).
//
// The MCP face stays a pointer (path + edge count + total payload bytes); the
// rendered graph never enters a response body (O64 token discipline, §5).

const dataflowArtifactName = "dataflow.md"

// dataflowEdgeColors gives each edgeType its own mermaid link colour (§2:
// "source→target 按 edgeType 分色").
var dataflowEdgeColors = map[string]string{
	"mapping":    "#4C78A8",
	"reference":  "#F58518",
	"shared_vfs": "#54A24B",
}

const dataflowDefaultEdgeColor = "#9D9D9D"

// dataflowArtifactPath returns the on-disk path of the rendered dataflow view.
func dataflowArtifactPath(outputBase, taskID string) string {
	return filepath.Join(outputBase, taskID, dataflowArtifactName)
}

// buildDataflowArtifact renders the dataflow view from the graph's coordination
// ledger. Returns "" when the task has no coordination edges (no file).
func buildDataflowArtifact(graph *schemas.TaskGraph) string {
	if graph == nil || len(graph.CoordinationEdges) == 0 {
		return ""
	}
	edges := graph.CoordinationEdges

	// Stable mermaid node ids by first appearance, so the diagram is diffable
	// against edge order.
	nodeIdx := make(map[string]int, len(edges)*2)
	nodeID := func(stepID string) string {
		if i, ok := nodeIdx[stepID]; ok {
			return fmt.Sprintf("n%d", i)
		}
		nodeIdx[stepID] = len(nodeIdx)
		return fmt.Sprintf("n%d", len(nodeIdx)-1)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Task dataflow — %s\n\n", graph.TaskID)
	b.WriteString("Rendered at terminal state from the task graph's `coordination_edges` ledger (same source as `manifest.json`).\n\n")
	b.WriteString("```mermaid\nflowchart LR\n")

	var total int64
	for i, e := range edges {
		total += e.Payload
		label := fmt.Sprintf("%s %d B", e.Type, e.Payload)
		fmt.Fprintf(&b, "    %s[\"%s\"] -->|%s| %s[\"%s\"]\n",
			nodeID(e.SourceID), mermaidLabelText(e.SourceID), label,
			nodeID(e.TargetID), mermaidLabelText(e.TargetID))
		color, ok := dataflowEdgeColors[e.Type]
		if !ok {
			color = dataflowDefaultEdgeColor
		}
		fmt.Fprintf(&b, "    linkStyle %d stroke:%s,stroke-width:2px\n", i, color)
	}
	b.WriteString("```\n\n")

	b.WriteString("## Edges\n\n")
	b.WriteString("| # | source | target | type | payload (B) |\n|---:|---|---|---|---:|\n")
	for i, e := range edges {
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %d |\n", i, e.SourceID, e.TargetID, e.Type, e.Payload)
	}
	fmt.Fprintf(&b, "\nTotal: %d edge(s), %d B payload.\n", len(edges), total)

	b.WriteString("\n## Missing mappings\n\n")
	var missing []string
	for id, st := range graph.Steps {
		if st != nil && len(st.MissingCtx) > 0 {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		b.WriteString("None.\n")
	} else {
		sort.Strings(missing)
		b.WriteString("| step | missing fields |\n|---|---|\n")
		for _, id := range missing {
			fmt.Fprintf(&b, "| %s | %s |\n", id, strings.Join(graph.Steps[id].MissingCtx, ", "))
		}
	}
	return b.String()
}

// mermaidLabelText strips characters that would break a mermaid quoted label.
func mermaidLabelText(s string) string {
	return strings.ReplaceAll(s, `"`, `'`)
}

// attachDataflowArtifact adds the get_task_status pointer (path + edge count +
// total payload bytes) — pointer only, never the rendered graph (§1, §5).
// Only terminal tasks with handoffs have an artifact, matching what
// persistGraph writes.
func (s *DirectedEngine) attachDataflowArtifact(status map[string]any, graph *schemas.TaskGraph) {
	if status == nil || graph == nil || len(graph.CoordinationEdges) == 0 || !isTerminalStatus(graph.Status) {
		return
	}
	var total int64
	for _, e := range graph.CoordinationEdges {
		total += e.Payload
	}
	status["dataflow_artifact"] = map[string]any{
		"path":          dataflowArtifactPath(s.outputBase, graph.TaskID),
		"edges":         len(graph.CoordinationEdges),
		"payload_bytes": total,
	}
}

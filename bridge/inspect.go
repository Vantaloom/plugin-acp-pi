package bridge

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// inspect answers _vantaloom/session/inspect: pi's own prompt is not shown (untouched), what Vantaloom appended is;
// the tools are the ones pi actually declared to the model — replayed from the system messages of its session
// (toolsAdded / toolsRemoved) once it has made a request, before that the ones it was started with.
func (s *session) inspect() acp.SessionInspectResult {
	res := acp.SessionInspectResult{Prompt: []acp.InspectPromptPart{{Label: "official", Visible: false}}}
	if strings.TrimSpace(s.appendPrompt) != "" {
		res.Prompt = append(res.Prompt, acp.InspectPromptPart{Label: "append", Text: s.appendPrompt, Visible: true})
	}
	names, ok := s.declaredTools()
	if !ok {
		names = slices.Clone(s.nativeTools)
		for n := range s.sessionTools {
			names = append(names, n)
		}
		slices.Sort(names)
	}
	hostPrefix := "mcp__" + hostMCPName + "__"
	for _, n := range names {
		if host, isHost := strings.CutPrefix(n, hostPrefix); isHost {
			res.Tools = append(res.Tools, acp.InspectTool{Name: host, Source: "mcp"})
			continue
		}
		desc := ""
		if t, own := s.sessionTools[n]; own {
			desc = t.Description
		}
		res.Tools = append(res.Tools, acp.InspectTool{Name: n, Description: desc, Source: "native"})
	}
	return res
}

func (s *session) declaredTools() ([]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := s.agent().call(ctx, map[string]any{"type": "get_entries"})
	if err != nil {
		return nil, false
	}
	var res struct {
		Entries []struct {
			Type    string `json:"type"`
			Message *struct {
				Role         string                  `json:"role"`
				ToolsAdded   []struct{ Name string } `json:"toolsAdded"`
				ToolsRemoved []struct{ Name string } `json:"toolsRemoved"`
			} `json:"message"`
			SystemMessage *struct {
				ToolsAdded []struct{ Name string } `json:"toolsAdded"`
			} `json:"systemMessage"`
		} `json:"entries"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return nil, false
	}
	declared := map[string]bool{}
	seen := false
	for _, e := range res.Entries {
		switch {
		case e.Type == "compaction" && e.SystemMessage != nil:
			declared = map[string]bool{}
			for _, t := range e.SystemMessage.ToolsAdded {
				declared[t.Name] = true
			}
			seen = true
		case e.Type == "message" && e.Message != nil && e.Message.Role == "system":
			for _, t := range e.Message.ToolsAdded {
				declared[t.Name] = true
			}
			for _, t := range e.Message.ToolsRemoved {
				delete(declared, t.Name)
			}
			seen = true
		}
	}
	if !seen {
		return nil, false
	}
	out := make([]string, 0, len(declared))
	for n := range declared {
		out = append(out, n)
	}
	slices.Sort(out)
	return out, true
}

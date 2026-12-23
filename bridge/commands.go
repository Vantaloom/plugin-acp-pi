package bridge

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// piCommand is one entry of pi's get_commands: a prompt template, a skill ("skill:<name>"), or an extension command.
type piCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
	SourceInfo  struct {
		Source string `json:"source"`
		Path   string `json:"path"`
	} `json:"sourceInfo"`
}

// bridgeCommands: what the bridge itself runs ("/compact" is pi's compaction through the host; "/plan" a plan turn).
var bridgeCommands = []acp.AvailableCommand{
	{Name: "compact", Description: "压缩上下文：之前的对话换成一份摘要"},
	acp.PlanTurnCommand(),
}

// announceCommands tells the host the session's slash commands: the bridge's, then pi's own prompt templates, skills
// and extension commands — the ones pi's built-in extensions register (llama.cpp router, MCP management…) are
// terminal tools and left out. Sending "/name args" passes the text to pi, which expands or runs it.
func (s *session) announceCommands(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := s.agent().call(cctx, map[string]any{"type": "get_commands"})
	if err != nil {
		log.Printf("[acp-pi] list pi's commands: %v", err)
		return
	}
	var res struct {
		Commands []piCommand `json:"commands"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		log.Printf("[acp-pi] read pi's commands: %v", err)
		return
	}
	commands := slices.Clone(bridgeCommands)
	for _, c := range piCommands(res.Commands) {
		commands = acp.WithCommand(commands, c)
	}
	s.mu.Lock()
	s.commands = commands
	s.reflectCommand = hasReflectCommand(res.Commands)
	s.mu.Unlock()
	s.b.emit(s.id, acp.AvailableCommandsUpdate(commands))
}

// hasReflectCommand: pi loaded the bridge extension's reflection command. Only then may the bridge send
// "/vantaloom-reflect": a "/name" pi does not know is a plain prompt, which would be queued into the running turn.
func hasReflectCommand(list []piCommand) bool {
	for _, c := range list {
		if strings.TrimSpace(c.Name) == reflectCommandName && c.Source == "extension" && strings.HasSuffix(c.SourceInfo.Path, extensionFile) {
			return true
		}
	}
	return false
}

func piCommands(list []piCommand) []acp.AvailableCommand {
	var out []acp.AvailableCommand
	for _, c := range list {
		name := strings.TrimSpace(c.Name)
		if name == "" || (c.Source == "extension" && c.SourceInfo.Source == "builtin") {
			continue
		}
		if strings.HasSuffix(c.SourceInfo.Path, extensionFile) {
			continue
		}
		out = append(out, acp.AvailableCommand{Name: name, Description: strings.TrimSpace(c.Description),
			Input: &acp.AvailableCommandInput{Hint: "参数（可选）"}})
	}
	return out
}

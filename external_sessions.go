package main

// The user's own pi sessions (`~/.pi/agent/sessions`, read only) imported as Vantaloom conversations (「导入已有会话」,
// L45), and Vantaloom conversations exported as pi session files pi lists for their folder and can continue
// (`pi --session`).

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"vantaloom.dev/plugins/acp-pi/sessions"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

var sessionCatalog = adapterkit.NewSessionCatalog()

// userAgentDir is the agent's pi folder: PI_CODING_AGENT_DIR from the agent's own environment variables, else this
// process's, else ~/.pi/agent.
func userAgentDir(ov *acphostv1.RuntimeOverrideConfig) (string, error) {
	if v := adapterkit.OverrideEnvOr(ov, "PI_CODING_AGENT_DIR", ""); v != "" {
		return v, nil
	}
	return sessions.DefaultAgentDir()
}

// sessionStore is the session folder 「导入已有会话」 reads: the folder chosen in the import dialog (L54; a pi agent
// folder counts as its `sessions`), else `sessions` under the agent's pi folder.
func sessionStore(ov *acphostv1.RuntimeOverrideConfig) (string, error) {
	if dir, set, err := adapterkit.SessionStoreOverride(ov, "sessions"); set || err != nil {
		return dir, err
	}
	agentDir, err := userAgentDir(ov)
	if err != nil {
		return "", err
	}
	return sessions.SessionsDir(agentDir), nil
}

func listPiSessions(ctx context.Context, req *acphostv1.AcpAdapterServiceListExternalSessionsRequest) (*acphostv1.AcpAdapterServiceListExternalSessionsResponse, error) {
	store, err := sessionStore(req.GetUserOverride())
	if err != nil {
		return nil, err
	}
	files, err := sessions.SessionFiles(store)
	if err != nil {
		return nil, err
	}
	entries, err := sessionCatalog.Peek(ctx, files, sessions.Peek)
	if err != nil {
		return nil, err
	}
	return adapterkit.PageSessions(entries, "pi", []string{store}, req), nil
}

func importPiSession(_ context.Context, req *acphostv1.AcpAdapterServiceImportExternalSessionRequest) (*acphostv1.AcpAdapterServiceImportExternalSessionResponse, error) {
	path := strings.TrimSpace(req.GetSourcePath())
	if path == "" {
		if strings.TrimSpace(req.GetSessionId()) == "" {
			return nil, errors.New("source_path or session_id is required")
		}
		store, err := sessionStore(req.GetUserOverride())
		if err != nil {
			return nil, err
		}
		if path, err = sessions.FindInStore(store, req.GetSessionId()); err != nil {
			return nil, err
		}
	}
	s, rounds, err := sessions.ReadRounds(path)
	if err != nil {
		return nil, err
	}
	return &acphostv1.AcpAdapterServiceImportExternalSessionResponse{Title: s.Title, Cwd: s.Cwd, Rounds: rounds}, nil
}

func exportPiSession(_ context.Context, req *acphostv1.AcpAdapterServiceExportExternalSessionRequest) (*acphostv1.AcpAdapterServiceExportExternalSessionResponse, error) {
	cwd := strings.TrimSpace(req.GetCwd())
	if cwd == "" {
		return nil, errors.New("export needs the conversation's working folder (pi files sessions by folder)")
	}
	syn := sessions.Synthesis{ID: sessions.NewSessionID(), Cwd: cwd, Name: strings.TrimSpace(req.GetTitle()), Created: time.Now(), Rounds: req.GetRounds()}
	dest := strings.TrimSpace(req.GetDestinationPath())
	if dest == "" {
		agentDir, err := userAgentDir(req.GetUserOverride())
		if err != nil {
			return nil, err
		}
		dest = sessions.ExportPath(agentDir, cwd, syn, syn.ID)
	}
	id, size, err := syn.WriteFile(filepath.Clean(dest))
	if err != nil {
		return nil, err
	}
	return &acphostv1.AcpAdapterServiceExportExternalSessionResponse{ExportedSessionId: id, ExportedPath: dest, BytesWritten: uint64(size)}, nil
}

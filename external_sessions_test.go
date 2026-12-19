package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"vantaloom.dev/plugins/acp-pi/sessions"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

// L54: the folder chosen in the import dialog (a pi agent folder or its sessions folder) is where sessions are listed
// and found; a folder that is gone is an error, never ~/.pi.
func TestPiListsTheChosenStore(t *testing.T) {
	agent := t.TempDir()
	path := filepath.Join(sessions.SessionDirFor(agent, "/w"), "2026-12-01T10-00-00-000Z_s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := `{"type":"session","version":3,"id":"s1","timestamp":"2026-12-01T10:00:00.000Z","cwd":"/w"}` + "\n" +
		`{"type":"message","id":"a","parentId":null,"timestamp":"2026-12-01T10:00:01.000Z","message":{"role":"user","content":"hi","timestamp":1}}` + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	for _, chosen := range []string{agent, sessions.SessionsDir(agent)} {
		ov := &acphostv1.RuntimeOverrideConfig{SessionStoreDir: chosen}
		res, err := listPiSessions(context.Background(), &acphostv1.AcpAdapterServiceListExternalSessionsRequest{UserOverride: ov})
		if err != nil || res.GetTotal() != 1 || res.GetStoreDirs()[0] != sessions.SessionsDir(agent) {
			t.Fatalf("chosen %s: %+v %v", chosen, res, err)
		}
		imp, err := importPiSession(context.Background(), &acphostv1.AcpAdapterServiceImportExternalSessionRequest{SessionId: "s1", UserOverride: ov})
		if err != nil || imp.GetTitle() != "hi" {
			t.Fatalf("import by id from the chosen store: %+v %v", imp, err)
		}
	}
	if _, err := listPiSessions(context.Background(), &acphostv1.AcpAdapterServiceListExternalSessionsRequest{
		UserOverride: &acphostv1.RuntimeOverrideConfig{SessionStoreDir: filepath.Join(agent, "gone")},
	}); err == nil {
		t.Fatal("a missing chosen folder must be an error")
	}
}

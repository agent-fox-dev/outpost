package workspaces

import (
	"context"
	"database/sql"

	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// Session is a workspace as a task's session needs it: where its
// repository is, the image its containers run and the hub spec with the
// credential opened.
type Session struct {
	ID            string
	Name          string
	Hub           string
	Repo          string
	HubURL        string
	DefaultBranch string
	Image         string
	Spec          hub.Spec
	// Models are the workspace's models by role.
	Models map[string]Model
}

// ForSession reads the workspace ref names, by id, else by name, with its
// hub's credential opened by the vault; none answers 404 MsgNotFound.
func ForSession(ctx context.Context, db *sql.DB, v *vault.Vault, ref string) (Session, error) {
	w, err := find(ctx, db, ref)
	if err != nil {
		return Session{}, err
	}
	spec, err := (&Handlers{Vault: v}).spec(w, true)
	if err != nil {
		return Session{}, err
	}
	return Session{
		ID: w.ID, Name: w.Name, Hub: w.Hub, Repo: w.Repo, HubURL: w.HubURL,
		DefaultBranch: w.DefaultBranch, Image: w.Image, Spec: spec, Models: w.Models,
	}, nil
}

package store_test

import (
	"context"
	"errors"
	"testing"

	"exocomp.dev/exocomp/internal/store"
)

func TestSourceAutoSyncToggleAndGuards(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()

	gitSrc, err := s.CreateSource(ctx, store.Source{
		Name: "infra", Kind: store.SourceGit, URI: "git@forge:o/r.git", Enabled: true, AutoSync: true,
	})
	if err != nil {
		t.Fatalf("create git source: %v", err)
	}
	if !gitSrc.AutoSync {
		t.Fatalf("git source AutoSync = false, want true")
	}

	off, err := s.SetSourceAutoSync(ctx, gitSrc.ID, false)
	if err != nil || off.AutoSync {
		t.Fatalf("disable auto-sync = %+v, %v", off, err)
	}
	on, err := s.SetSourceAutoSync(ctx, gitSrc.ID, true)
	if err != nil || !on.AutoSync {
		t.Fatalf("enable auto-sync = %+v, %v", on, err)
	}

	pathSrc, err := s.CreateSource(ctx, store.Source{
		Name: "local", Kind: store.SourcePath, URI: "/srv/local", Enabled: true, AutoSync: true,
	})
	if err != nil {
		t.Fatalf("create path source: %v", err)
	}
	if pathSrc.AutoSync {
		t.Fatal("path source stored AutoSync = true, want false")
	}
	if _, err := s.SetSourceAutoSync(ctx, pathSrc.ID, true); !errors.Is(err, store.ErrValidation) {
		t.Fatalf("SetSourceAutoSync(path) err = %v, want ErrValidation", err)
	}
	if _, err := s.SetSourceAutoSync(ctx, 9999, true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SetSourceAutoSync(missing) err = %v, want ErrNotFound", err)
	}
}

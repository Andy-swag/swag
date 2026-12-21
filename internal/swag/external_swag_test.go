package swag

import "testing"

func TestAnnotateSwagExternal(t *testing.T) {
	srv := &Server{
		sup: &Super{
			st: &State{
				Workers: map[string]*Worker{
					"sync-stage2": {Name: "sync-stage2", Session: "11111111-2222-3333-4444-555555555555"},
				},
			},
		},
	}

	orig := []*External{
		{ID: "ag-11111111-2222-3333-4444-555555555555@mac", Kind: "agy", Cwd: "/work/project", Title: "Stage 2"},
		{ID: "ag-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee@mac", Kind: "agy", Cwd: "/Users/alice/.swag/dream-work", Title: "Morning Review"},
		{ID: "ag-99999999-8888-7777-6666-555555555555@mac", Kind: "agy", Cwd: "/Users/alice/Projects", Title: "My Client Chat"},
	}

	got := srv.annotateSwagExternal(orig)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if !got[0].BySwag || got[0].SwagWorker != "sync-stage2" {
		t.Fatalf("worker session not tagged: %+v", got[0])
	}
	if !got[1].BySwag || got[1].SwagWorker != routerName {
		t.Fatalf("dream-work session not tagged: %+v", got[1])
	}
	if got[2].BySwag || got[2].SwagWorker != "" {
		t.Fatalf("user client session falsely tagged: %+v", got[2])
	}
	// Original cached pointers must never be mutated in place.
	if orig[0].BySwag || orig[1].BySwag {
		t.Fatalf("annotateSwagExternal mutated input slice in place")
	}

	hOrig := []*Ended{
		{ID: "h1", Name: "sync-stage2", Session: "old-sess", Cwd: "/work/project"},
		{ID: "h2", Name: "my-manual", Session: "manual-sess", Cwd: "/Users/alice/Projects"},
	}
	hGot := srv.annotateSwagHistory(hOrig)
	if !hGot[0].BySwag || hGot[1].BySwag {
		t.Fatalf("annotateSwagHistory mismatch: %+v %+v", hGot[0], hGot[1])
	}
	if hOrig[0].BySwag {
		t.Fatalf("annotateSwagHistory mutated input slice in place")
	}
}

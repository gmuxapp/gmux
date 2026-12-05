package centralstore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func regWithParent(id, parent, cwd string, at UnixMillis) RunnerRegistration {
	r := registration(id, "shell", cwd, true, at)
	if parent != "" {
		p := SessionID(parent)
		r.ParentSessionID = &p
	}
	return r
}

func mustRegister(t *testing.T, s *Store, r RunnerRegistration) Session {
	t.Helper()
	out, _, err := s.RegisterRunner(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// everyParentIsFamily classifies every session as a semantic agent, so the
// store-mechanics tests below see the whole parent_session_id tree as one
// family. Edge selection itself is covered by the DismissalSubtree tests.
func everyParentIsFamily(Session) bool { return true }

// treeFixture: parent p with child c and grandchild g, plus an unrelated
// root sibling x, all placed in project "one".
func treeFixture(t *testing.T, s *Store) {
	t.Helper()
	registrationCatalog(t, s)
	mustRegister(t, s, regWithParent("p", "", "/one", 10))
	mustRegister(t, s, regWithParent("c", "p", "/one", 20))
	mustRegister(t, s, regWithParent("g", "c", "/one", 30))
	mustRegister(t, s, regWithParent("x", "", "/one", 40))
}

func TestDismissSessionTreeRecursive(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)
	before := mustSession(t, s, "c")

	dismissed, result, err := s.DismissSessionTree(ctx, "p", 500, everyParentIsFamily)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dismissed, []SessionID{"p", "c", "g"}) {
		t.Fatalf("dismissed=%v", dismissed)
	}
	if !result.Changed || !result.SessionsDirty || !result.WorldDirty {
		t.Fatalf("result=%#v", result)
	}
	for _, id := range []SessionID{"p", "c", "g"} {
		v := mustSession(t, s, id)
		if v.DismissedAt == nil || *v.DismissedAt != 500 {
			t.Fatalf("%s not dismissed: %#v", id, v.DismissedAt)
		}
		if p := localPlacement(t, s, id); p != nil {
			t.Fatalf("%s placement must be removed: %#v", id, p)
		}
	}
	// Hidden, not forgotten: row, provenance, and history retained.
	after := mustSession(t, s, "c")
	if after.ParentSessionID == nil || *after.ParentSessionID != "p" {
		t.Fatalf("launch provenance lost: %#v", after.ParentSessionID)
	}
	if after.CreatedAt != before.CreatedAt || after.Version != before.Version+1 {
		t.Fatalf("history lost: before=%#v after=%#v", before, after)
	}
	// The surviving sibling's root scope is repaired densely.
	if p := localPlacement(t, s, "x"); p == nil || p.scope != "r" || p.pos != 0 {
		t.Fatalf("sibling scope not repaired: %#v", p)
	}
	if v := mustSession(t, s, "x"); v.DismissedAt != nil {
		t.Fatalf("unrelated sibling dismissed: %#v", v)
	}
}

func TestDismissSessionTreeFollowsReparentedOwnership(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)
	x := SessionID("x")
	if _, err := s.SetSessionParent(ctx, "c", &x); err != nil {
		t.Fatal(err)
	}

	dismissed, _, err := s.DismissSessionTree(ctx, "x", 500, everyParentIsFamily)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dismissed, []SessionID{"x", "c", "g"}) {
		t.Fatalf("dismissed reparented tree=%v", dismissed)
	}
	if mustSession(t, s, "p").DismissedAt != nil {
		t.Fatal("former parent dismissed with reparented subtree")
	}
}

func TestDismissSessionTreeRepairsChildSiblingScope(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	registrationCatalog(t, s)
	mustRegister(t, s, regWithParent("p", "", "/one", 10))
	for i, id := range []string{"c1", "c2", "c3"} {
		mustRegister(t, s, regWithParent(id, "p", "/one", UnixMillis(20+i)))
	}

	if _, _, err := s.DismissSessionTree(ctx, "c2", 500, everyParentIsFamily); err != nil {
		t.Fatal(err)
	}
	p1 := localPlacement(t, s, "c1")
	p3 := localPlacement(t, s, "c3")
	if p1 == nil || p3 == nil || p1.scope != "c:l:p" || p3.scope != "c:l:p" || p1.pos != 0 || p3.pos != 1 {
		t.Fatalf("child scope not dense: c1=%#v c3=%#v", p1, p3)
	}
	if pp := localPlacement(t, s, "p"); pp == nil || pp.scope != "r" || pp.pos != 0 {
		t.Fatalf("parent scope disturbed: %#v", pp)
	}
}

func TestDismissSessionTreeSkipsAlreadyDismissedMembers(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)

	if _, _, err := s.DismissSessionTree(ctx, "g", 100, everyParentIsFamily); err != nil {
		t.Fatal(err)
	}
	dismissed, _, err := s.DismissSessionTree(ctx, "p", 500, everyParentIsFamily)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dismissed, []SessionID{"p", "c"}) {
		t.Fatalf("dismissed=%v", dismissed)
	}
	if v := mustSession(t, s, "g"); v.DismissedAt == nil || *v.DismissedAt != 100 {
		t.Fatalf("earlier dismissal timestamp overwritten: %#v", v.DismissedAt)
	}
}

func TestDismissDismissedRootConvergesResurfacedDescendants(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)
	if _, _, err := s.DismissSessionTree(ctx, "p", 100, everyParentIsFamily); err != nil {
		t.Fatal(err)
	}
	// The child re-registers: dismissal cleared, visible again.
	mustRegister(t, s, regWithParent("c", "p", "/one", 200))
	if v := mustSession(t, s, "c"); v.DismissedAt != nil {
		t.Fatalf("re-registration must clear dismissal: %#v", v)
	}

	dismissed, result, err := s.DismissSessionTree(ctx, "p", 500, everyParentIsFamily)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dismissed, []SessionID{"c"}) || !result.Changed {
		t.Fatalf("dismissed=%v result=%#v", dismissed, result)
	}
	if v := mustSession(t, s, "p"); *v.DismissedAt != 100 {
		t.Fatalf("already-dismissed root re-stamped: %#v", v.DismissedAt)
	}
	if v := mustSession(t, s, "c"); v.DismissedAt == nil || *v.DismissedAt != 500 {
		t.Fatalf("resurfaced child not converged: %#v", v.DismissedAt)
	}
}

func TestDismissSessionTreeNoOpAndErrors(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)

	if _, _, err := s.DismissSessionTree(ctx, "missing", 1, everyParentIsFamily); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("err=%v", err)
	}
	if _, _, err := s.DismissSessionTree(ctx, "", 1, everyParentIsFamily); err == nil {
		t.Fatal("empty id must be rejected")
	}
	if _, _, err := s.DismissSessionTree(ctx, "p", -1, everyParentIsFamily); err == nil {
		t.Fatal("negative timestamp must be rejected")
	}

	if _, _, err := s.DismissSessionTree(ctx, "p", 100, everyParentIsFamily); err != nil {
		t.Fatal(err)
	}
	dismissed, result, err := s.DismissSessionTree(ctx, "p", 200, everyParentIsFamily)
	if err != nil || dismissed != nil || result.Changed || result.SessionsDirty || result.WorldDirty {
		t.Fatalf("fully dismissed subtree must be a silent no-op: %v %#v err=%v", dismissed, result, err)
	}
}

func TestDismissSessionTreeRollsBackAtomically(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)
	s.beforePlacementFinalize = func() error { return errors.New("injected") }
	if _, _, err := s.DismissSessionTree(ctx, "p", 500, everyParentIsFamily); err == nil {
		t.Fatal("injected fault must fail the transaction")
	}
	s.beforePlacementFinalize = nil
	for _, id := range []SessionID{"p", "c", "g"} {
		if v := mustSession(t, s, id); v.DismissedAt != nil {
			t.Fatalf("partial dismissal leaked for %s", id)
		}
		if p := localPlacement(t, s, id); p == nil {
			t.Fatalf("placement lost for %s despite rollback", id)
		}
	}
}

func TestDismissedSessionHiddenFromSnapshotButRetained(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)
	if _, _, err := s.DismissSessionTree(ctx, "p", 500, everyParentIsFamily); err != nil {
		t.Fatal(err)
	}
	snap, err := s.ReadSnapshot(ctx, SnapshotQuery{IncludeSessions: true, IncludeProjects: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Sessions) != 1 || snap.Sessions[0].ID != "x" {
		t.Fatalf("dismissed rows must be hidden: %#v", snap.Sessions)
	}
	if _, ok, err := s.Session(ctx, "g"); err != nil || !ok {
		t.Fatalf("dismissed row must be retained: ok=%v err=%v", ok, err)
	}
}

// Undismissal placement is emergent: a re-registering dismissed child is
// rematched and appended, and groups under its launch parent only when the
// parent is visible (placed) in the same project — a dismissed parent has no
// placement, so the child resurfaces as a root.
func TestUndismissalResurfacesAsRootWhenParentDismissed(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)
	if _, _, err := s.DismissSessionTree(ctx, "p", 500, everyParentIsFamily); err != nil {
		t.Fatal(err)
	}
	mustRegister(t, s, regWithParent("c", "p", "/one", 600))
	p := localPlacement(t, s, "c")
	if p == nil || p.scope != "r" || p.pos != 1 { // appended after surviving root "x"
		t.Fatalf("child must resurface as appended root: %#v", p)
	}
	if v := mustSession(t, s, "c"); v.ParentSessionID == nil || *v.ParentSessionID != "p" {
		t.Fatalf("provenance must survive undismissal: %#v", v)
	}
}

func TestUndismissalResurfacesUnderVisibleParent(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s)
	if _, _, err := s.DismissSessionTree(ctx, "c", 500, everyParentIsFamily); err != nil {
		t.Fatal(err)
	}
	mustRegister(t, s, regWithParent("c", "p", "/one", 600))
	p := localPlacement(t, s, "c")
	if p == nil || p.scope != "c:l:p" || p.pos != 0 {
		t.Fatalf("child must regroup under its visible parent: %#v", p)
	}
	// Undismissal is per-registered-runner, never recursive: the grandchild
	// (dismissed as part of c's subtree) stays hidden and unplaced.
	if v := mustSession(t, s, "g"); v.DismissedAt == nil {
		t.Fatalf("grandchild must stay dismissed: %#v", v)
	}
	if g := localPlacement(t, s, "g"); g != nil {
		t.Fatalf("dismissed grandchild must stay unplaced: %#v", g)
	}
}

func TestParentDeletionPromotesChildrenAsGenuineRoots(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	registrationCatalog(t, s)
	mustRegister(t, s, regWithParent("p", "", "/one", 10))
	mustRegister(t, s, regWithParent("c1", "p", "/one", 20))
	mustRegister(t, s, regWithParent("c2", "p", "/one", 30))
	mustRegister(t, s, regWithParent("g", "c2", "/one", 40))
	mustRegister(t, s, regWithParent("x", "", "/one", 50))
	parent := mustSession(t, s, "p")

	result, err := s.RemoveSessionAtVersion(ctx, "p", parent.Version)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || !result.SessionsDirty || !result.WorldDirty {
		t.Fatalf("result=%#v", result)
	}
	if _, ok, err := s.Session(ctx, "p"); err != nil || ok {
		t.Fatalf("parent must be deleted: ok=%v err=%v", ok, err)
	}
	c1 := mustSession(t, s, "c1")
	c2 := mustSession(t, s, "c2")
	g := mustSession(t, s, "g")
	if c1.ParentSessionID != nil || c2.ParentSessionID != nil {
		t.Fatalf("children parents not cleared: %#v %#v", c1.ParentSessionID, c2.ParentSessionID)
	}
	if g.ParentSessionID == nil || *g.ParentSessionID != "c2" {
		t.Fatalf("grandchild provenance must survive: %#v", g.ParentSessionID)
	}
	// Root scope repaired densely across all affected scopes; grandchild
	// stays grouped under its (now root) parent.
	positions := map[SessionID]int64{}
	for _, id := range []SessionID{"c1", "c2", "x"} {
		p := localPlacement(t, s, id)
		if p == nil || p.scope != "r" {
			t.Fatalf("%s must be a root: %#v", id, p)
		}
		positions[id] = p.pos
	}
	seen := map[int64]bool{}
	for id, pos := range positions {
		if pos < 0 || pos > 2 || seen[pos] {
			t.Fatalf("root scope not dense: %s at %d (%v)", id, pos, positions)
		}
		seen[pos] = true
	}
	if p := localPlacement(t, s, "g"); p == nil || p.scope != "c:l:c2" || p.pos != 0 {
		t.Fatalf("grandchild scope: %#v", p)
	}
}

func TestDismissalSubtreeBreadthFirstSorted(t *testing.T) {
	root := SessionID("root")
	childA, childB := SessionID("child-a"), SessionID("child-b")
	rows := []Session{
		{ID: "unrelated"},
		{ID: childB, ParentSessionID: &root},
		{ID: "grandchild", ParentSessionID: &childA},
		{ID: root},
		{ID: childA, ParentSessionID: &root},
	}
	got := DismissalSubtree(rows, root, everyParentIsFamily)
	want := []SessionID{root, childA, childB, "grandchild"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestDismissalSubtreeFollowsOnlyFamilyEdges pins #550: a session launched
// from a non-agent (a shell, editor, or plain process) records that parent
// but is presented as its own root, so dismissing the launcher must not reach
// it. Family edges below an agent are still followed, and the walk stops at
// the first non-agent: agent → shell is family, shell → its launch is not.
func TestDismissalSubtreeFollowsOnlyFamilyEdges(t *testing.T) {
	agent, shell, agentKid := SessionID("agent"), SessionID("shell"), SessionID("agent-kid")
	rows := []Session{
		{ID: agent, Adapter: "pi"},
		{ID: shell, Adapter: "shell", ParentSessionID: &agent},
		{ID: "launched-from-shell", Adapter: "pi", ParentSessionID: &shell},
		{ID: agentKid, Adapter: "pi", ParentSessionID: &agent},
		{ID: "agent-grandkid", Adapter: "shell", ParentSessionID: &agentKid},
	}
	semantic := func(v Session) bool { return v.Adapter == "pi" }

	if got, want := DismissalSubtree(rows, shell, semantic), []SessionID{shell}; !reflect.DeepEqual(got, want) {
		t.Fatalf("shell scope = %v, want %v", got, want)
	}
	want := []SessionID{agent, agentKid, shell, "agent-grandkid"}
	if got := DismissalSubtree(rows, agent, semantic); !reflect.DeepEqual(got, want) {
		t.Fatalf("agent scope = %v, want %v", got, want)
	}
	if got, want := DismissalSubtree(rows, agent, nil), []SessionID{agent}; !reflect.DeepEqual(got, want) {
		t.Fatalf("nil classifier scope = %v, want %v", got, want)
	}
}

// TestDismissSessionTreeLeavesNonFamilyLaunchesVisible is the store half of
// #550: the transaction hides only the family scope, and the surviving
// launch keeps its placement and its recorded parent.
func TestDismissSessionTreeLeavesNonFamilyLaunchesVisible(t *testing.T) {
	ctx := context.Background()
	s := openKernelStore(t)
	treeFixture(t, s) // p → c → g, all shell rows
	onlyP := func(v Session) bool { return v.ID == "p" }

	dismissed, _, err := s.DismissSessionTree(ctx, "p", 500, onlyP)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dismissed, []SessionID{"p", "c"}) {
		t.Fatalf("dismissed=%v, want [p c]", dismissed)
	}
	g := mustSession(t, s, "g")
	if g.DismissedAt != nil {
		t.Fatalf("launch of a non-agent was dismissed: %#v", g.DismissedAt)
	}
	if g.ParentSessionID == nil || *g.ParentSessionID != "c" {
		t.Fatalf("recorded parent changed: %#v", g.ParentSessionID)
	}
	// Its recorded parent is hidden, so it is placed as a root, appended
	// after the surviving root x.
	if p := localPlacement(t, s, "g"); p == nil || p.scope != "r" || p.pos != 1 {
		t.Fatalf("surviving launch must stay placed as a root: %#v", p)
	}
}

// BenchmarkDismissalSubtree mirrors the browser repro corpus: 1,000 stored
// sessions, 500 of them family children of the dismissed root.
func BenchmarkDismissalSubtree(b *testing.B) {
	root := SessionID("root")
	rows := make([]Session, 0, 1000)
	rows = append(rows, Session{ID: root, Adapter: "pi"})
	for i := 0; i < 500; i++ {
		rows = append(rows, Session{ID: SessionID(fmt.Sprintf("child-%04d", i)), Adapter: "shell", ParentSessionID: &root})
	}
	for i := 0; i < 499; i++ {
		rows = append(rows, Session{ID: SessionID(fmt.Sprintf("other-%04d", i)), Adapter: "shell"})
	}
	semantic := func(v Session) bool { return v.Adapter == "pi" }

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if got := DismissalSubtree(rows, root, semantic); len(got) != 501 {
			b.Fatalf("got %d sessions, want 501", len(got))
		}
	}
}

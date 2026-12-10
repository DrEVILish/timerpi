package timerpi

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestRunMutationRestoresRuntimeOnSaveError(t *testing.T) {
	failSave := false
	show := Show{ID: 1, Title: "Main"}
	cues := []Cue{{ID: 1, ShowID: 1, Pos: 1, Label: "Talk", DurationMS: 60000}}
	rt := Runtime{ShowID: 1, Rate: DefaultRate}
	eng, err := NewEngine(1, EngineDeps{
		Show:     func() (Show, error) { return show, nil },
		Cues:     func() ([]Cue, error) { return cues, nil },
		Messages: func() ([]Message, error) { return nil, nil },
		Stamp:    func() int64 { return 1000 },
		Now:      func() int64 { return 1000 },
		Load:     func() (Runtime, bool, error) { return rt, true, nil },
		Save: func(next Runtime) error {
			if failSave {
				return errors.New("disk full")
			}
			rt = next
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	failSave = true
	if err := eng.Start(1); err == nil {
		t.Fatal("expected save error")
	}
	snap, err := eng.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Runtime.Running || snap.Runtime.ActivePos != 0 {
		t.Fatalf("runtime leaked uncommitted mutation: %+v", snap.Runtime)
	}
}

func TestSetWaitingIPRequiresMatchingToken(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.RegisterWaitingToken("Stage TV", "host1", "secret-tok"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetWaitingIP("Stage TV", "host1", "secret-tok", "10.0.0.5"); err != nil {
		t.Fatal(err)
	}
	// Wrong or empty token must not overwrite the IP.
	if err := db.SetWaitingIP("Stage TV", "host1", "wrong-tok", "10.9.9.9"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetWaitingIP("Stage TV", "host1", "", "10.8.8.8"); err != nil {
		t.Fatal(err)
	}
	ws, err := db.ListWaiting()
	if err != nil || len(ws) != 1 {
		t.Fatalf("list waiting: %v %+v", err, ws)
	}
	if ws[0].IP != "10.0.0.5" {
		t.Fatalf("IP = %q, want 10.0.0.5", ws[0].IP)
	}
}

func TestVoteAndSubmitRejectClosedItem(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, rooms, err := db.CreateEvent("Conf", "secret123", []string{"Main"})
	if err != nil {
		t.Fatal(err)
	}
	show := rooms[0]
	p, err := db.CreatePoll(Poll{ShowID: show.ID, Kind: KindPoll, Question: "Fav?", Options: `["A","B"]`, Correct: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ShowTo(show.ID, p.ID, "audience", true); err != nil {
		t.Fatal(err)
	}
	if err := db.Vote(show.ID, p.ID, "p1", "0"); err != nil {
		t.Fatalf("open vote: %v", err)
	}
	if err := db.SetResults(show.ID, p.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := db.Vote(show.ID, p.ID, "p2", "1"); err == nil {
		t.Fatal("vote accepted after SetResults")
	}
	qa, err := db.CreatePoll(Poll{ShowID: show.ID, Kind: KindWordCloud, Question: "Word?", AutoApprove: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ShowTo(show.ID, qa.ID, "audience", true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Submit(show.ID, qa.ID, "Fast", "p1"); err != nil {
		t.Fatalf("open submit: %v", err)
	}
	if err := db.ShowTo(show.ID, qa.ID, "audience", false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Submit(show.ID, qa.ID, "Late", "p2"); err == nil {
		t.Fatal("submit accepted after taking off air")
	}
}

package routes_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"testing"

	"timerpi/boards"
	"timerpi/timerpi"
)

func TestBundlePreservesPollRoundAndRemapsPresetBoardID(t *testing.T) {
	src := newAPITest(t)
	if err := boards.Migrate(src.db.DB); err != nil {
		t.Fatal(err)
	}
	if _, err := boards.CreateBoard(src.db.DB, src.showID, "Spare", ""); err != nil {
		t.Fatal(err)
	}
	b, err := boards.CreateBoard(src.db.DB, src.showID, "Stage", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.db.SavePreset(src.showID, "Opening", `{"screens":[{"name":"TV1","theme":"cue-lab","boardId":`+itoa(b.ID)+`}]}`); err != nil {
		t.Fatal(err)
	}
	p, err := src.db.CreatePoll(timerpi.Poll{ShowID: src.showID, Kind: timerpi.KindPoll, Question: "Ready?", Options: `["Yes","No"]`, Correct: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.db.ResetPoll(src.showID, p.ID); err != nil {
		t.Fatal(err)
	}

	evSrc, ok := src.db.ResolveEvent(src.eventCode)
	if !ok {
		t.Fatal("src event missing")
	}
	raw, err := src.deps.ExportEvent(evSrc.ID)
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	dst := newAPITest(t)
	if err := boards.Migrate(dst.db.DB); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := boards.CreateBoard(dst.db.DB, dst.showID, "Existing", ""); err != nil {
			t.Fatal(err)
		}
	}
	ev, err := dst.deps.ImportEvent(raw)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	rooms, err := dst.db.ListRooms(ev.ID)
	if err != nil || len(rooms) != 1 {
		t.Fatalf("rooms: %v %d", err, len(rooms))
	}
	dstShowID := rooms[0].ID

	polls, err := dst.db.ListPolls(dstShowID)
	if err != nil || len(polls) != 1 || polls[0].Round != 1 {
		t.Fatalf("poll round lost: %+v err=%v", polls, err)
	}

	dstBoards, err := boards.ListBoards(dst.db.DB, dstShowID)
	if err != nil {
		t.Fatal(err)
	}
	var stageID int64
	for _, dbd := range dstBoards {
		if dbd.Name == "Stage" {
			stageID = dbd.ID
		}
	}
	if stageID == 0 || stageID == b.ID {
		t.Fatalf("unexpected dst stageID=%d (src=%d)", stageID, b.ID)
	}
	presets, err := dst.db.ListPresets(dstShowID)
	if err != nil || len(presets) != 1 {
		t.Fatalf("presets: %v %+v", err, presets)
	}
	var doc struct {
		Screens []struct {
			BoardID int64 `json:"boardId"`
		} `json:"screens"`
	}
	if err := json.Unmarshal([]byte(presets[0].Data), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Screens) != 1 || doc.Screens[0].BoardID != stageID {
		t.Fatalf("preset boardId = %+v, want %d", doc.Screens, stageID)
	}
}

func TestImportRejectsUnknownMode(t *testing.T) {
	ts := newAPITest(t)
	if _, err := ts.db.CreateCue(ts.showID, timerpi.Cue{Label: "Keep me", DurationMS: 60000}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("mode", "apend")
	fw, _ := w.CreateFormFile("file", "run.csv")
	_, _ = fw.Write([]byte("Title,Duration\nNew,5\n"))
	_ = w.Close()

	code, body := ts.call("POST", "/api/shows/"+ts.showCode+"/import", buf.Bytes(), w.FormDataContentType())
	if code != http.StatusBadRequest {
		t.Fatalf("unknown mode status = %d, want 400 (body=%s)", code, string(body))
	}
	cues, _ := ts.db.ListCues(ts.showID)
	if len(cues) != 1 || cues[0].Label != "Keep me" {
		t.Fatalf("existing cues modified on invalid mode: %+v", cues)
	}
}

// eventbundle.go — the whole event as one copy (VENUE-CLOUD §4, §6). Used
// box-to-box and box-to-cloud with the password hashes and the screens'
// keys, so a copy works like the original. The Event Technician's download
// (apiEventExport, PRODUCT E4) is the same copy with those secrets removed.
//
//   - A box paired from the cloud pulls its event and becomes its home.
//   - Member boxes mirror the primary, so a takeover has the event.
//   - The primary streams its copy to the cloud (the venue's copy wins).
//
// Codes are kept (the audience QR codes must work on both sides), and an
// existing room keeps its id (live sessions are keyed by it).
package routes

import (
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"timerpi/boards"
	"timerpi/buildinfo"
	"timerpi/timerpi"
)

const eventBundleVersion = 1

type eventBundle struct {
	Kind       string             `json:"kind,omitempty"` // eventFileKind on a download
	Version    int                `json:"version"`
	ExportedAt int64              `json:"exportedAt"`
	Generator  string             `json:"generator"`
	Event      eventBundleEvent   `json:"event"`
	Boards     []eventBundleBoard `json:"boards,omitempty"`
	Map        *showFileAssetRef  `json:"map,omitempty"`
	Rooms      []eventBundleRoom  `json:"rooms"`
}

type eventBundleEvent struct {
	Code      string `json:"code"`
	Name      string `json:"name"`
	SuperHash string `json:"superHash"`
	Theme     string `json:"theme"`
	EndsAt    int64  `json:"endsAt"`
}

type eventBundleBoard struct {
	ID     int64           `json:"id"`   // bundle-local (screens reference it)
	Room   string          `json:"room"` // owning room's code
	Name   string          `json:"name"`
	Layout json.RawMessage `json:"layout"`
}

type eventBundleRoom struct {
	Code     string              `json:"code"`
	Title    string              `json:"title"`
	Pos      int64               `json:"pos"`
	RoomPW   string              `json:"roomPW"` // the stored hash
	Notes    string              `json:"notes"`
	DayStart string              `json:"dayStart"`
	Blanked  bool                `json:"blanked"`
	Runtime  timerpi.Runtime     `json:"runtime"`
	Cues     []timerpi.Cue       `json:"cues"`
	Messages []timerpi.Message   `json:"messages"`
	Polls    []showFilePoll      `json:"polls,omitempty"`
	Votes    []showFileVote      `json:"votes,omitempty"`
	Screens  []eventBundleScreen `json:"screens,omitempty"`
	Presets  []showFilePreset    `json:"presets,omitempty"`
}

type eventBundleScreen struct {
	Name     string `json:"name"`
	Theme    string `json:"theme"`
	Room     string `json:"room"`
	BoardID  int64  `json:"boardId"`
	Kind     string `json:"kind"`
	Rotation int    `json:"rotation"`
	Template string `json:"template"`
	Key      string `json:"key"`
}

// ExportEvent builds the event's copy.
func (d *Deps) ExportEvent(eventID int64) ([]byte, error) {
	ev, err := d.Store.GetEvent(eventID)
	if err != nil {
		return nil, err
	}
	rooms, err := d.Store.ListRooms(eventID)
	if err != nil {
		return nil, err
	}
	b := eventBundle{
		Version: eventBundleVersion, ExportedAt: time.Now().UnixMilli(), Generator: buildinfo.Version,
		Event: eventBundleEvent{Code: ev.Code, Name: ev.Name, SuperHash: ev.SuperHash, Theme: ev.Theme, EndsAt: ev.EndsAt},
		Rooms: []eventBundleRoom{},
	}
	if ev.MapAsset > 0 {
		if a, aerr := d.Store.GetAsset(ev.MapAsset); aerr == nil {
			b.Map = &showFileAssetRef{ID: 1, Name: a.Name, Mime: a.Mime, Data: dataURL(a)}
		}
	}
	roomCode := map[int64]string{}
	for _, r := range rooms {
		roomCode[r.ID] = r.Code
	}
	var boardX map[int64]int64
	for i, r := range rooms {
		room := eventBundleRoom{Code: r.Code, Title: r.Title, Pos: r.RoomPos, RoomPW: r.RoomPW, Notes: r.Notes, DayStart: r.DayStart, Blanked: r.Blanked}
		if room.Cues, err = d.Store.ListCues(r.ID); err != nil {
			return nil, err
		}
		if room.Messages, err = d.Store.ListMessages(r.ID); err != nil {
			return nil, err
		}
		if rt, _, rerr := d.Store.LoadRuntime(r.ID); rerr == nil {
			room.Runtime = rt
		}
		if room.Polls, room.Votes, err = d.bundlePolls(r.ID); err != nil {
			return nil, err
		}
		bs, bx, screens, presets, err := d.exportRoomLayout(r.ID)
		if err != nil {
			return nil, err
		}
		if i == 0 { // boards belong to the event: one list, keyed once
			boardX = bx
			for _, bd := range bs {
				b.Boards = append(b.Boards, eventBundleBoard{ID: boardX[bd.ID], Room: roomCode[bd.ShowID], Name: bd.Name, Layout: json.RawMessage(bd.LayoutJSON())})
			}
		}
		keys, err := d.Store.ScreenKeys(r.ID)
		if err != nil {
			return nil, err
		}
		for _, s := range screens {
			room.Screens = append(room.Screens, eventBundleScreen{Name: s.Name, Theme: s.Theme, Room: s.Room, BoardID: boardX[s.BoardID],
				Kind: s.Kind, Rotation: s.Rotation, Template: s.Template, Key: keys[s.Name]})
		}
		for _, p := range presets {
			room.Presets = append(room.Presets, showFilePreset{Name: p.Name, Data: remapPresetBoards(p.Data, boardX)})
		}
		b.Rooms = append(b.Rooms, room)
	}
	return json.Marshal(b)
}

// ImportEvent makes this box's (or the cloud's) copy of the event match the
// bundle: the event is created under its code if new, rooms are matched by
// code (kept ids), refilled, added or removed.
func (d *Deps) ImportEvent(raw []byte) (timerpi.Event, error) {
	b, err := decodeEventCopy(raw)
	if err != nil {
		return timerpi.Event{}, err
	}
	return d.applyEventCopy(b, eventCopyScope{})
}

func (d *Deps) ImportVenueCopy(raw []byte, code, meshKey string) (timerpi.Event, error) {
	b, err := decodeEventCopy(raw)
	if err != nil {
		return timerpi.Event{}, err
	}
	if code != b.Event.Code || meshKey == "" {
		return timerpi.Event{}, errEventCopyOwnership
	}
	return d.applyEventCopy(b, eventCopyScope{mirrorKey: meshKey})
}

func decodeEventCopy(raw []byte) (eventBundle, error) {
	var b eventBundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fmt.Errorf("not an event copy: %w", err)
	}
	if b.Version != eventBundleVersion {
		return b, fmt.Errorf("unsupported event copy version %d", b.Version)
	}
	b.Event.Code = timerpi.NormalizeCode(b.Event.Code)
	return b, validateEventCopy(b)
}

type eventCopyScope struct {
	event       timerpi.Event // event authenticated by the cloud uplink
	registerKey string        // authenticated key proposed for a new event
	mirrorKey   string        // local pairing key for a venue replica
	final       bool
}

var errEventCopyOwnership = errors.New("the event copy conflicts with event ownership")

func (s eventCopyScope) authorize(db *timerpi.DB, code string) (timerpi.Event, bool, error) {
	switch {
	case s.event.ID != 0:
		return s.authorizeUplink(db, code)
	case s.registerKey != "", s.mirrorKey != "":
		return s.authorizeNewCopy(db, code)
	default:
		return timerpi.Event{}, false, nil
	}
}

func (s eventCopyScope) authorizeNewCopy(db *timerpi.DB, code string) (timerpi.Event, bool, error) {
	var existing timerpi.Event
	err := db.Get(&existing, `SELECT * FROM events WHERE code = ?`, code)
	if errors.Is(err, sql.ErrNoRows) {
		return existing, false, nil
	}
	if err != nil {
		return existing, false, err
	}
	if s.registerKey != "" {
		if sameMeshKey(existing.MeshKey, s.registerKey) {
			return existing, true, nil // an interrupted registration may be retried
		}
		return existing, false, errEventCopyOwnership
	}
	if existing.MeshKey != "" && !sameMeshKey(existing.MeshKey, s.mirrorKey) {
		return existing, false, errEventCopyOwnership
	}
	return existing, false, nil
}

func (s eventCopyScope) authorizeUplink(db *timerpi.DB, code string) (timerpi.Event, bool, error) {
	if code != s.event.Code {
		return timerpi.Event{}, false, errEventCopyOwnership
	}
	existing, err := db.GetEvent(s.event.ID)
	if err != nil {
		return existing, false, err
	}
	if existing.Code != code || !sameMeshKey(existing.MeshKey, s.event.MeshKey) {
		return existing, false, errEventCopyOwnership
	}
	if s.final && existing.ReleasedAt > 0 && existing.Home == "" {
		return existing, true, nil
	}
	if existing.Home != "venue" || existing.ReleasedAt > 0 {
		return existing, false, errEventCopyOwnership
	}
	return existing, false, nil
}

func sameMeshKey(stored, submitted string) bool {
	return stored != "" && hmac.Equal([]byte(stored), []byte(submitted))
}

func (s eventCopyScope) recordAuthority(store *timerpi.DB, id int64) error {
	switch {
	case s.registerKey != "":
		if err := store.SetEventMeshKey(id, s.registerKey); err != nil {
			return err
		}
		return store.SetEventHome(id, "venue")
	case s.mirrorKey != "":
		return store.SetEventMeshKey(id, s.mirrorKey)
	case s.final:
		if err := store.SetEventHome(id, ""); err != nil {
			return err
		}
		return store.MarkEventReleased(id, time.Now())
	default:
		return nil
	}
}

func (d *Deps) applyEventCopy(b eventBundle, scope eventCopyScope) (timerpi.Event, error) {
	var ev timerpi.Event
	var removed, changed []int64
	write := func() ([]int64, error) {
		err := d.Store.WriteTransaction(func(store *timerpi.DB) error {
			existing, skip, err := scope.authorize(store, b.Event.Code)
			if err != nil || skip {
				ev = existing
				return err
			}
			copyDeps := &Deps{Store: store}
			ev, removed, changed, err = copyDeps.importEvent(b)
			if err != nil {
				return err
			}
			if err := scope.recordAuthority(store, ev.ID); err != nil {
				return err
			}
			ev, err = store.GetEvent(ev.ID)
			return err
		})
		return append(append([]int64{}, removed...), changed...), err
	}
	var err error
	if d.Engines != nil {
		err = d.Engines.ReplaceShows(write)
	} else {
		_, err = write()
	}
	if err != nil {
		return timerpi.Event{}, err
	}
	for _, id := range removed {
		d.forgetRoom(id)
	}
	for _, id := range changed {
		d.notifyShow(id)
		if d.Hub != nil {
			d.Hub.BroadcastPoll(id)
		}
	}
	return ev, nil
}

// validateEventCopy checks identities before replacing any rows.
func validateEventCopy(b eventBundle) error {
	if !timerpi.ValidCode(timerpi.NormalizeCode(b.Event.Code)) {
		return fmt.Errorf("bad event code")
	}
	rooms := map[string]bool{}
	for _, r := range b.Rooms {
		code := timerpi.NormalizeCode(r.Code)
		if !timerpi.ValidCode(code) || rooms[code] {
			return fmt.Errorf("bad or duplicate room code %q", r.Code)
		}
		rooms[code] = true
	}
	layouts := map[int64]bool{}
	for _, bd := range b.Boards {
		if bd.ID <= 0 || layouts[bd.ID] {
			return fmt.Errorf("bad or duplicate layout id %d", bd.ID)
		}
		if bd.Room != "" && !rooms[timerpi.NormalizeCode(bd.Room)] {
			return fmt.Errorf("unknown layout room %q", bd.Room)
		}
		layouts[bd.ID] = true
	}
	for _, r := range b.Rooms {
		for _, screen := range r.Screens {
			if screen.BoardID != 0 && !layouts[screen.BoardID] {
				return fmt.Errorf("screen %s: unknown layout %d", screen.Name, screen.BoardID)
			}
		}
	}
	return nil
}

// importEvent runs against a private transaction view; it never publishes.
func (d *Deps) importEvent(b eventBundle) (timerpi.Event, []int64, []int64, error) {
	var removed, changed []int64
	ev, ok := d.Store.ResolveEvent(b.Event.Code)
	if !ok {
		var err error
		if ev, err = d.Store.CreateEventWithCode(b.Event.Code, b.Event.Name, b.Event.SuperHash); err != nil {
			return timerpi.Event{}, nil, nil, err
		}
	}
	if err := d.Store.UpdateEventCopy(ev.ID, b.Event.Name, b.Event.SuperHash, b.Event.Theme, b.Event.EndsAt); err != nil {
		return timerpi.Event{}, nil, nil, err
	}
	existing, err := d.Store.ListRooms(ev.ID)
	if err != nil {
		return timerpi.Event{}, nil, nil, err
	}
	byCode := map[string]timerpi.Show{}
	for _, r := range existing {
		byCode[r.Code] = r
	}
	if err := d.Store.ClearEventBoards(ev.ID); err != nil {
		return timerpi.Event{}, nil, nil, err
	}
	ids := map[string]int64{}
	keep := map[int64]bool{}
	for _, r := range b.Rooms {
		sh, ok := byCode[timerpi.NormalizeCode(r.Code)]
		if !ok {
			if sh, err = d.Store.CreateRoomWithCode(ev.ID, r.Code, r.Title); err != nil {
				return timerpi.Event{}, nil, nil, err
			}
		}
		ids[sh.Code] = sh.ID
		keep[sh.ID] = true
	}
	for _, r := range existing {
		if !keep[r.ID] {
			if err := d.Store.DeleteShow(r.ID); err != nil {
				return timerpi.Event{}, nil, nil, err
			}
			removed = append(removed, r.ID)
		}
	}
	boardX := map[int64]int64{}
	for _, bd := range b.Boards {
		owner := ids[timerpi.NormalizeCode(bd.Room)]
		if owner == 0 && len(b.Rooms) > 0 {
			owner = ids[timerpi.NormalizeCode(b.Rooms[0].Code)]
		}
		nb, berr := boards.CreateBoard(d.Store, owner, bd.Name, string(bd.Layout))
		if berr != nil {
			return timerpi.Event{}, nil, nil, fmt.Errorf("layout %s: %w", bd.Name, berr)
		}
		boardX[bd.ID] = nb.ID
	}
	for _, r := range b.Rooms {
		id := ids[timerpi.NormalizeCode(r.Code)]
		changed = append(changed, id)
		if err := d.fillRoomCopy(id, r, boardX); err != nil {
			return timerpi.Event{}, nil, nil, fmt.Errorf("room %s: %w", r.Code, err)
		}
	}
	mapID := int64(0)
	if b.Map != nil {
		data, err := dataURLBytes(b.Map.Data)
		if err != nil {
			return timerpi.Event{}, nil, nil, fmt.Errorf("map: %w", err)
		}
		mime, ok := sniffImage(data)
		if !ok {
			return timerpi.Event{}, nil, nil, fmt.Errorf("map: unsupported image")
		}
		cur, err := d.Store.GetAsset(ev.MapAsset)
		if err == nil && string(cur.Bytes) == string(data) {
			mapID = cur.ID
		} else {
			na, err := d.Store.CreateAsset(ev.ID, b.Map.Name, mime, data)
			if err != nil {
				return timerpi.Event{}, nil, nil, err
			}
			mapID = na.ID
		}
	}
	if err := d.Store.SetEventMap(ev.ID, mapID); err != nil {
		return timerpi.Event{}, nil, nil, err
	}
	ev, err = d.Store.GetEvent(ev.ID)
	return ev, removed, changed, err
}

// fillRoomCopy replaces one room's content with the copy's.
func (d *Deps) fillRoomCopy(id int64, r eventBundleRoom, boardX map[int64]int64) error {
	if err := d.Store.UpdateRoomCopy(id, r.Title, r.Pos, r.RoomPW, r.Notes, r.DayStart, r.Blanked); err != nil {
		return err
	}
	if err := d.Store.ClearRoomContent(id); err != nil {
		return err
	}
	rc := roomContent{Cues: r.Cues, Messages: r.Messages, Polls: r.Polls, Votes: r.Votes,
		Screens: r.Screens, Presets: r.Presets, Runtime: r.Runtime}
	if err := d.restoreRoom(id, rc, boardX); err != nil {
		return err
	}
	return nil
}

// eventFileKind marks a downloaded event file (PRODUCT E4). The download
// is the event copy WITHOUT secrets: no password hashes and no screen keys
// (a file passed around must not open the original event or its keyed
// screens). Importing it makes a NEW event with new codes; the importer
// sets its password, rooms come in without passwords, screens get fresh
// keys when they are next set up.
const eventFileKind = "timerpi-event"

// GET /api/events/:code/export — the Event Technician's download.
func (d *Deps) apiEventExport(c *gin.Context) {
	ev, ok := d.requireSuper(c)
	if !ok {
		return
	}
	raw, err := d.ExportEvent(ev.ID)
	var b eventBundle
	if err == nil {
		err = json.Unmarshal(raw, &b)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
		return
	}
	b.Kind = eventFileKind
	b.Event.Code, b.Event.SuperHash = "", ""
	for i := range b.Rooms {
		b.Rooms[i].RoomPW = ""
		for j := range b.Rooms[i].Screens {
			b.Rooms[i].Screens[j].Key = ""
		}
	}
	c.Header("Content-Disposition", `attachment; filename="timerpi-event-`+exportName(ev.Name)+`.json"`)
	c.JSON(http.StatusOK, b)
}

// POST /api/events/import — multipart {file, password} (or JSON
// {file: <the event file>, password}): the file becomes a NEW event with
// new codes, and this browser is its Event Technician. Bounded like
// creating an event (anyone may create one).
func (d *Deps) apiEventImportNew(c *gin.Context) {
	if d.Store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false})
		return
	}
	if d.BoxEvent != nil && d.BoxEvent() != "" {
		c.JSON(http.StatusConflict, gin.H{"ok": false, "error": "This box belongs to an event. Import events on the cloud."})
		return
	}
	var raw []byte
	pw := c.PostForm("password")
	if fh, ferr := c.FormFile("file"); ferr == nil {
		f, oerr := fh.Open()
		if oerr == nil {
			raw, _ = io.ReadAll(f)
			f.Close()
		}
	} else if uploadTooBig(ferr) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": uploadTooBigMsg})
		return
	} else {
		var body struct {
			File     json.RawMessage `json:"file"`
			Password string          `json:"password"`
		}
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "Choose a TimerPi event file (.json) to import"})
			return
		}
		raw, pw = body.File, body.Password
	}
	if !validSuperPassword(pw) {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": superPasswordRule})
		return
	}
	var b eventBundle
	if err := json.Unmarshal(raw, &b); err != nil || b.Kind != eventFileKind || b.Version != eventBundleVersion {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "That is not a TimerPi event file (download one from Event Technician → Export event)"})
		return
	}
	if len(b.Rooms) == 0 || len(b.Rooms) > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "The event file needs 1 to 50 rooms"})
		return
	}
	if !eventCreateLimit.allow(c.ClientIP(), time.Now()) {
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "error": "Too many new events from this device — try again in a few minutes"})
		return
	}
	if n, cerr := d.Store.CountEvents(); cerr == nil && n >= maxEventsPerBox {
		c.JSON(http.StatusConflict, gin.H{"ok": false, "error": "This box is full of events — delete old ones first"})
		return
	}
	titles := make([]string, len(b.Rooms))
	for i, r := range b.Rooms {
		titles[i] = r.Title
		if strings.TrimSpace(r.Title) == "" {
			titles[i] = fmt.Sprintf("Room %d", i+1)
		}
	}
	name := strings.TrimSpace(b.Event.Name)
	if name == "" {
		name = "Imported event"
	}
	ev, rooms, err := d.Store.CreateEvent(name, pw, titles)
	if err != nil || len(rooms) != len(b.Rooms) {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": fmt.Sprint("could not create the event: ", err)})
		return
	}
	// Point the copy at the new event and rooms, then fill them with the
	// same code path a box uses (ImportEvent matches rooms by code).
	newCode := map[string]string{}
	for i := range b.Rooms {
		newCode[timerpi.NormalizeCode(b.Rooms[i].Code)] = rooms[i].Code
		b.Rooms[i].Code, b.Rooms[i].RoomPW = rooms[i].Code, ""
		for j := range b.Rooms[i].Screens {
			b.Rooms[i].Screens[j].Key = ""
		}
	}
	for i := range b.Boards {
		b.Boards[i].Room = newCode[timerpi.NormalizeCode(b.Boards[i].Room)]
	}
	b.Event.Code, b.Event.SuperHash, b.Event.Name = ev.Code, ev.SuperHash, name
	fixed, _ := json.Marshal(b)
	imported, err := d.ImportEvent(fixed)
	if err != nil {
		_ = d.Store.DeleteEvent(ev.ID)
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "could not import the event: " + err.Error()})
		return
	}
	ev = imported
	d.setSuperSession(c, ev)
	c.JSON(http.StatusCreated, gin.H{"ok": true, "code": ev.Code, "codeFmt": timerpi.FmtCode(ev.Code), "admin": "/e/" + ev.Code + "/admin"})
}

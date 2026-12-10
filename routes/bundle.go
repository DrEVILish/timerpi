// bundle.go — the §11.9 full-fidelity show bundle: what v2 exports beyond
// the v1 cues/messages/schedule (polls with moderation state, their votes,
// screens, boards, presets, zone + map asset) and how it re-keys on import.
package routes

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"timerpi/boards"
	"timerpi/timerpi"
)

// fillBundleExtras loads the §11.9 sections of a v2 export. Export ids are
// the bundle's LIST POSITIONS (1..N, parents before children — the order
// bundlePolls emits), so the importer can re-key without any id table.
func (d *Deps) fillBundleExtras(id int64, sf *showFile) error {
	var err error
	if sf.Polls, sf.Votes, err = d.bundlePolls(id); err != nil {
		return err
	}
	bs, boardX, screens, presets, err := d.exportRoomLayout(id)
	if err != nil {
		return err
	}
	for _, b := range bs {
		sf.Boards = append(sf.Boards, showFileBoard{ID: boardX[b.ID], Name: b.Name, Layout: json.RawMessage(b.LayoutJSON())})
	}
	for _, r := range screens {
		sf.Screens = append(sf.Screens, showFileScreen{Name: r.Name, Theme: r.Theme, Room: r.Room, BoardID: boardX[r.BoardID]})
	}
	for _, p := range presets {
		sf.Presets = append(sf.Presets, showFilePreset{Name: p.Name, Data: remapPresetBoards(p.Data, boardX)})
	}
	// The event's venue map rides along (STATUS C10: no more zone maps).
	if sh, serr := d.Store.GetShow(id); serr == nil {
		if ev, eerr := d.Store.GetEvent(sh.EventID); eerr == nil && ev.MapAsset > 0 {
			if a, aerr := d.Store.GetAsset(ev.MapAsset); aerr == nil {
				sf.Assets = append(sf.Assets, showFileAssetRef{
					ID: int64(len(sf.Assets) + 1), Name: a.Name, Mime: a.Mime, Data: dataURL(a),
				})
				sf.MapIndex = int64(len(sf.Assets))
			}
		}
	}
	return nil
}

// exportRoomLayout lists the event's boards (boardX: live id → export id
// 1..N) plus one room's screens and presets, for the show file and the
// event copy.
func (d *Deps) exportRoomLayout(id int64) (bs []boards.Board, boardX map[int64]int64, screens []timerpi.Screen, presets []showFilePreset, err error) {
	boardX = map[int64]int64{}
	list, err := boards.ListBoards(d.Store.DB, id)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("boards: %w", err)
	}
	bs = list
	for i, b := range list {
		boardX[b.ID] = int64(i + 1)
	}
	screens, err = d.Store.ListScreens(id)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("screens: %w", err)
	}
	ps, err := d.Store.ListPresets(id)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("presets: %w", err)
	}
	for _, p := range ps {
		presets = append(presets, showFilePreset{Name: p.Name, Data: json.RawMessage(p.Data)})
	}
	return bs, boardX, screens, presets, nil
}

// bundlePolls exports a room's interactions and votes. Export ids are the
// list positions (1..N, parents before children), so an importer re-keys
// without an id table. ListPolls order is updated-relative and would
// interleave them, hence two passes.
func (d *Deps) bundlePolls(id int64) (out []showFilePoll, votes []showFileVote, err error) {
	polls, err := d.Store.ListPolls(id)
	if err != nil {
		return nil, nil, fmt.Errorf("polls: %w", err)
	}
	pollX := map[int64]int64{} // live poll id → export id
	for _, kids := range []bool{false, true} {
		for _, p := range polls {
			if (p.Parent != 0) == kids {
				pollX[p.ID] = int64(len(pollX) + 1)
			}
		}
	}
	for _, kids := range []bool{false, true} {
		for _, p := range polls {
			if (p.Parent != 0) != kids {
				continue
			}
			out = append(out, showFilePoll{
				ID: pollX[p.ID], Kind: p.Kind, Question: p.Question,
				Options: p.Options, Correct: p.Correct, State: p.State,
				Parent: pollX[p.Parent], Author: p.Author, Ts: p.Ts,
				ToAudience: p.ToAudience, ToPresenter: p.ToPresenter, Spot: pollX[p.Spot], AutoApprove: p.AutoApprove, Round: p.Round,
			})
			vs, verr := d.Store.ListVotes(p.ID)
			if verr != nil {
				return nil, nil, fmt.Errorf("votes: %w", verr)
			}
			for _, v := range vs {
				votes = append(votes, showFileVote{PollID: pollX[p.ID], Peer: v.Peer, Choice: v.Choice, Ts: v.Ts})
			}
		}
	}
	return out, votes, nil
}

// remapPresetBoards rewrites screens[].boardId inside a preset JSON document
// through boardX (preserving every other field untouched).
func remapPresetBoards(raw json.RawMessage, boardX map[int64]int64) json.RawMessage {
	if len(raw) == 0 || len(boardX) == 0 {
		return raw
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	screens, ok := doc["screens"].([]any)
	if !ok {
		return raw
	}
	changed := false
	for _, item := range screens {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if f, ok := m["boardId"].(float64); ok && f > 0 {
			if mapped := boardX[int64(f)]; mapped != 0 {
				m["boardId"] = mapped
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// roomContent is what a show file or an event copy restores into a room.
type roomContent struct {
	Cues     []timerpi.Cue
	Messages []timerpi.Message
	Polls    []showFilePoll
	Votes    []showFileVote
	Screens  []eventBundleScreen
	Presets  []showFilePreset
	Runtime  timerpi.Runtime
}

// restoreRoom writes rc into room id (cue ids re-numbered, screens re-keyed
// through boardX). Polls broadcast only when there are any.
func (d *Deps) restoreRoom(id int64, rc roomContent, boardX map[int64]int64) error {
	cues := make([]timerpi.Cue, len(rc.Cues))
	for i, c := range rc.Cues {
		c.ID, c.ShowID = 0, 0
		cues[i] = c
	}
	if err := d.Store.ReplaceCues(id, cues); err != nil {
		return fmt.Errorf("cues: %w", err)
	}
	for _, m := range rc.Messages {
		nm, err := d.Store.CreateMessage(id, m.Text, m.Color)
		if err != nil {
			return fmt.Errorf("message: %w", err)
		}
		if m.ShownAt > 0 {
			if err := d.Store.ShowMessage(id, nm.ID, m.ShownAt); err != nil {
				return fmt.Errorf("message shown state: %w", err)
			}
		}
	}
	if len(rc.Polls) > 0 || len(rc.Votes) > 0 {
		if err := d.restoreBundlePolls(id, rc.Polls, rc.Votes); err != nil {
			return err
		}
	}
	for _, s := range rc.Screens {
		if s.BoardID != 0 && boardX[s.BoardID] == 0 {
			return fmt.Errorf("screen %s: unknown layout %d", s.Name, s.BoardID)
		}
		if err := d.Store.SetScreenConfig(id, s.Name, s.Theme, boardX[s.BoardID], s.Room); err != nil {
			return fmt.Errorf("screen %s: %w", s.Name, err)
		}
		if err := d.Store.SetScreenLook(id, s.Name, s.Kind, s.Rotation); err != nil {
			return err
		}
		if s.Template != "" {
			if err := d.Store.SetScreenTemplate(id, s.Name, s.Template); err != nil {
				return err
			}
		}
		if s.Key != "" {
			if err := d.Store.SetScreenKey(id, s.Name, s.Key); err != nil {
				return err
			}
		}
	}
	for _, p := range rc.Presets {
		if len(p.Data) > 0 && string(p.Data) != "null" {
			data := remapPresetBoards(p.Data, boardX)
			if _, err := d.Store.SavePreset(id, p.Name, string(data)); err != nil {
				return fmt.Errorf("preset: %w", err)
			}
		}
	}
	rt := rc.Runtime
	rt.ShowID = id
	if rt.Rate <= 0 {
		rt.Rate = timerpi.DefaultRate
	}
	if err := d.Store.SaveRuntime(rt); err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	return nil
}

// restoreBundleVotes attaches vote rows via the export-slot → db-id map
// the import loop built (DB UNIQUE absorbs a double import).
func (d *Deps) restoreBundleVotes(pollX map[int64]int64, votes []showFileVote) error {
	for _, v := range votes {
		dbID := pollX[v.PollID]
		if dbID == 0 {
			return fmt.Errorf("vote: unknown interaction %d", v.PollID)
		}
		if err := d.Store.VoteRaw(dbID, v.Peer, v.Choice, v.Ts); err != nil {
			return fmt.Errorf("vote: %w", err)
		}
	}
	return nil
}

// dataURL encodes asset bytes as an inline data URL.
func dataURL(a timerpi.Asset) string {
	return fmt.Sprintf("data:%s;base64,%s", a.Mime, base64.StdEncoding.EncodeToString(a.Bytes))
}

// dataURLBytes reverses a data URL ("data:mime;base64,…") into raw bytes.
func dataURLBytes(du string) ([]byte, error) {
	i := strings.Index(du, ";base64,")
	if i < 0 {
		return nil, fmt.Errorf("timerpi: asset payload not a base64 data URL")
	}
	return base64.StdEncoding.DecodeString(du[i+len(";base64,"):])
}

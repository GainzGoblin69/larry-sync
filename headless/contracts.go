package headless

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"grout/romm"
)

// Contracts: the challenges between friends that RomM TV keeps on the RomM
// server. The device only looks at them: it lists the running ones, with
// everyone's progress when a RetroAchievements web API key is on the card.
//
// RomM TV keeps a contract as a public collection holding the game, its details
// as JSON after a marker in the description. Answers (accept, decline), call
// offs, payouts and early wins are public notes on the game, tagged, with JSON
// after the same marker.

const (
	contractMarker = "[romm-tv-contract]"
	contractTag    = "romm-tv-contract"
	contractHour   = int64(3_600_000)

	// ContractsFileName is where the running contracts are written, beside the
	// catalog, for the menu to read.
	ContractsFileName = "contracts.tsv"

	raAPIBase = "https://retroachievements.org/API/"
)

// ContractAnswer is someone's answer to an invitation.
type ContractAnswer struct {
	Accept bool
	At     int64 // epoch millis
}

// Contract is one challenge, as RomM TV writes it.
type Contract struct {
	ID       int
	Creator  string
	Players  []string // everyone invited, the creator first
	RomID    int
	RAGameID int
	Game     string
	Platform string
	Created  int64
	Duration int64
	Reward   string

	Answers     map[string]ContractAnswer // by lowercase username
	CancelledBy string
	WonBy       string
	WonAt       int64
}

type contractJSON struct {
	Creator  string   `json:"creator"`
	Players  []string `json:"players"`
	RomID    int      `json:"romId"`
	RAGameID int      `json:"raGameId"`
	Game     string   `json:"game"`
	Platform string   `json:"platform"`
	Created  int64    `json:"created"`
	Start    int64    `json:"start"`
	Duration int64    `json:"duration"`
	End      int64    `json:"end"`
	Reward   string   `json:"reward"`
}

// parseContract reads a collection's description; nil when it is not a contract.
func parseContract(id int, description string) *Contract {
	at := strings.Index(description, contractMarker)
	if at < 0 {
		return nil
	}
	var raw contractJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(description[at+len(contractMarker):])), &raw); err != nil {
		return nil
	}
	if raw.RomID == 0 || len(raw.Players) == 0 {
		return nil
	}
	created := raw.Created
	if created == 0 {
		created = raw.Start
	}
	duration := raw.Duration
	if duration == 0 {
		duration = raw.End - created
	}
	if duration < contractHour {
		duration = contractHour
	}
	return &Contract{
		ID: id, Creator: raw.Creator, Players: raw.Players, RomID: raw.RomID, RAGameID: raw.RAGameID,
		Game: raw.Game, Platform: raw.Platform, Created: created, Duration: duration, Reward: raw.Reward,
		Answers: map[string]ContractAnswer{},
	}
}

func sameUser(a, b string) bool { return strings.EqualFold(a, b) }

func (c *Contract) invited() []string {
	var out []string
	for _, p := range c.Players {
		if !sameUser(p, c.Creator) {
			out = append(out, p)
		}
	}
	return out
}

func (c *Contract) answerOf(user string) (ContractAnswer, bool) {
	a, ok := c.Answers[strings.ToLower(user)]
	return a, ok
}

// Participants are who compete: the creator and everyone who accepted.
func (c *Contract) Participants() []string {
	out := []string{c.Creator}
	for _, p := range c.invited() {
		if a, ok := c.answerOf(p); ok && a.Accept {
			out = append(out, p)
		}
	}
	return out
}

// started: everyone answered and someone accepted. The clock starts with the
// last answer.
func (c *Contract) started() bool {
	accepted := 0
	for _, p := range c.invited() {
		a, ok := c.answerOf(p)
		if !ok {
			return false
		}
		if a.Accept {
			accepted++
		}
	}
	return accepted > 0
}

// Start is when the clock started (0 before then).
func (c *Contract) Start() int64 {
	if !c.started() {
		return 0
	}
	start := int64(0)
	for _, p := range c.invited() {
		if a, ok := c.answerOf(p); ok && a.At > start {
			start = a.At
		}
	}
	if start == 0 {
		start = c.Created
	}
	return start
}

// End is when it ends: its time is up, or someone finished the game first.
func (c *Contract) End() int64 {
	if !c.started() {
		return 0
	}
	end := c.Start() + c.Duration
	if c.WonAt > 0 && c.WonAt < end {
		end = c.WonAt
	}
	return end
}

// Active: running now.
func (c *Contract) Active(now int64) bool {
	return c.CancelledBy == "" && c.started() && now < c.End()
}

// applyNote takes in one tagged note on the contract's game. Notes come
// newest first, so someone's latest answer is the one kept.
func (c *Contract) applyNote(note romm.RomNote) {
	at := strings.Index(note.Content, contractMarker)
	if at < 0 {
		return
	}
	var o struct {
		Contract int    `json:"contract"`
		User     string `json:"user"`
		Answer   string `json:"answer"`
		At       int64  `json:"at"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(note.Content[at+len(contractMarker):])), &o) != nil || o.Contract != c.ID {
		return
	}
	inList := func(list []string) string {
		for _, p := range list {
			if sameUser(p, o.User) {
				return p
			}
		}
		return ""
	}
	switch o.Answer {
	case "won":
		if name := inList(c.Participants()); name != "" && o.At > 0 && (c.WonBy == "" || o.At < c.WonAt) {
			c.WonBy, c.WonAt = name, o.At
		}
		return
	case "paid":
		return
	case "cancel":
		if name := inList(c.Players); name != "" {
			c.CancelledBy = name
		}
		return
	}
	user := strings.ToLower(o.User)
	if user == "" || inList(c.invited()) == "" {
		return
	}
	if _, seen := c.Answers[user]; seen {
		return
	}
	when, ok := noteMillis(note.CreatedAt)
	if !ok {
		return
	}
	c.Answers[user] = ContractAnswer{Accept: o.Answer == "accept", At: when}
}

// noteMillis reads RomM's and RetroAchievements' UTC times
// ("2026-12-08T20:06:00.123+00:00", "2024-05-20 12:34:56").
func noteMillis(value string) (int64, bool) {
	if len(value) < 19 {
		return 0, false
	}
	t, err := time.Parse("2006-01-02 15:04:05", strings.Replace(value[:19], "T", " ", 1))
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

// Standing is someone's progress in a contract.
type Standing struct {
	User     string
	Score    int
	Total    int
	Unit     string // "milestones" or "points"
	LastAt   int64
	Finished bool
	FinishAt int64
	Presence string
}

// raAchievement is one achievement in RetroAchievements' game progress.
type raAchievement struct {
	Points             int     `json:"Points"`
	DateEarned         *string `json:"DateEarned"`
	DateEarnedHardcore *string `json:"DateEarnedHardcore"`
	TypeLower          *string `json:"type"`
	TypeUpper          *string `json:"Type"`
}

func (a raAchievement) kind() string {
	if a.TypeLower != nil && *a.TypeLower != "" {
		return *a.TypeLower
	}
	if a.TypeUpper != nil {
		return *a.TypeUpper
	}
	return ""
}

// firstEarned is when it was first earned, softcore or hardcore.
func (a raAchievement) firstEarned() (int64, bool) {
	best, found := int64(0), false
	for _, d := range []*string{a.DateEarned, a.DateEarnedHardcore} {
		if d == nil {
			continue
		}
		if t, ok := noteMillis(*d); ok && (!found || t < best) {
			best, found = t, true
		}
	}
	return best, found
}

// RAWeb asks RetroAchievements' web API.
type RAWeb struct {
	Key  string
	Base string
	HTTP *http.Client
}

func (r RAWeb) get(ctx context.Context, endpoint string, params url.Values, out any) error {
	params.Set("y", r.Key)
	base := r.Base
	if base == "" {
		base = raAPIBase
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base+endpoint+".php?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "LarryBoyAdvanced")
	client := r.HTTP
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return fmt.Errorf("RetroAchievements did not accept the web API key")
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("RetroAchievements answered HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func (r RAWeb) achievements(ctx context.Context, user string, game int) ([]raAchievement, error) {
	var o struct {
		Achievements json.RawMessage `json:"Achievements"`
	}
	if err := r.get(ctx, "API_GetGameInfoAndUserProgress", url.Values{"u": {user}, "g": {strconv.Itoa(game)}}, &o); err != nil {
		return nil, err
	}
	var byID map[string]raAchievement
	if json.Unmarshal(o.Achievements, &byID) == nil {
		out := make([]raAchievement, 0, len(byID))
		for _, a := range byID {
			out = append(out, a)
		}
		return out, nil
	}
	var list []raAchievement
	_ = json.Unmarshal(o.Achievements, &list)
	return list, nil
}

func (r RAWeb) presence(ctx context.Context, user string, game int) string {
	var o struct {
		LastGameID      int    `json:"LastGameID"`
		RichPresenceMsg string `json:"RichPresenceMsg"`
	}
	if r.get(ctx, "API_GetUserProfile", url.Values{"u": {user}}, &o) != nil || o.LastGameID != game {
		return ""
	}
	return o.RichPresenceMsg
}

// standingOf works out someone's progress as RomM TV does: unlocks during the
// contract, counting the game's progression and win achievements when its set
// has at least two (how far they got), or points otherwise. Finishing is every
// counted achievement earned, the last of them during the contract.
func standingOf(user string, all []raAchievement, start, end int64, presence string) Standing {
	var milestones []raAchievement
	for _, a := range all {
		if k := a.kind(); k == "progression" || k == "win_condition" {
			milestones = append(milestones, a)
		}
	}
	useMilestones := len(milestones) >= 2
	counted := all
	if useMilestones {
		counted = milestones
	}
	s := Standing{User: user, Unit: "points", Presence: presence}
	if useMilestones {
		s.Unit = "milestones"
		s.Total = len(milestones)
	} else {
		for _, a := range all {
			s.Total += a.Points
		}
	}
	latest, allEarned := int64(0), len(counted) > 0
	for _, a := range counted {
		at, ok := a.firstEarned()
		if !ok {
			allEarned = false
			continue
		}
		if at > latest {
			latest = at
		}
		if at >= start && at <= end {
			if useMilestones {
				s.Score++
			} else {
				s.Score += a.Points
			}
			if at > s.LastAt {
				s.LastAt = at
			}
		}
	}
	if allEarned && latest >= start && latest <= end {
		s.Finished, s.FinishAt = true, latest
	}
	return s
}

// sortStandings puts the leader first: who finished first, then the highest
// score, then who got there first.
func sortStandings(list []Standing) {
	far := int64(1) << 62
	orNever := func(v int64) int64 {
		if v == 0 {
			return far
		}
		return v
	}
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		fa, fb := far, far
		if a.Finished {
			fa = a.FinishAt
		}
		if b.Finished {
			fb = b.FinishAt
		}
		if fa != fb {
			return fa < fb
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return orNever(a.LastAt) < orNever(b.LastAt)
	})
}

// ReadRAFile reads the username and web API key from retroachievements.txt
// ("username: name", "web api key: key"; = works as well as :).
func ReadRAFile(path string) (username, key string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cut := strings.IndexAny(line, ":=")
		if cut < 0 {
			continue
		}
		name := strings.ToLower(strings.Join(strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(line[:cut])), " "))
		value := strings.TrimSpace(line[cut+1:])
		switch name {
		case "username", "user":
			username = value
		case "web api key", "api key", "webapikey", "apikey", "key":
			key = value
		}
	}
	return username, key
}

func tsvField(s string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(s)
}

// Contracts finds the running contracts and writes them, with everyone's
// progress when there is a web API key, to dir/contracts.tsv:
//
//	#	<updated millis>	<1 with progress, 0 without>	<your RetroAchievements name>
//	C	<id>	<game>	<platform>	<payout>	<start millis>	<end millis>	<players, comma separated>	<RomM game id>	<RetroAchievements game id>
//	S	<id>	<user>	<score>	<total>	<unit>	<finished 0/1>	<what they're doing in the game>
//
// No C lines: nothing running, and the menu hides Contracts.
func (s *Session) Contracts(ctx context.Context, dir, raFile string) error {
	err := s.contracts(ctx, dir, raFile)
	// why the last look failed, beside the file, for File Access; gone once one works
	problem := filepath.Join(dir, "contracts-error.txt")
	if err != nil {
		_ = os.WriteFile(problem, []byte(time.Now().Format(time.RFC3339)+"  "+err.Error()+"\n"), 0o644)
	} else {
		_ = os.Remove(problem)
	}
	return err
}

func (s *Session) contracts(ctx context.Context, dir, raFile string) error {
	logger := slog.Default()
	// Started in the background as Wi-Fi comes up, when names may not resolve
	// for a few seconds yet: a few tries before giving up.
	var err error
	for try := 0; try < 4; try++ {
		if err = s.Online(); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	if err != nil {
		return err
	}
	s.Events.Stage("contracts", "Looking for contracts")
	client := s.client()
	collections, err := client.GetCollections()
	if err != nil {
		return fmt.Errorf("could not read contracts from RomM: %w", err)
	}
	var contracts []*Contract
	for _, c := range collections {
		if contract := parseContract(c.ID, c.Description); contract != nil {
			contracts = append(contracts, contract)
		}
	}
	notes := map[int][]romm.RomNote{}
	for _, c := range contracts {
		if _, done := notes[c.RomID]; done {
			continue
		}
		list, err := client.GetRomNotes(c.RomID, contractTag)
		if err != nil {
			logger.Warn("Could not read a contract game's notes", "rom", c.RomID, "error", err)
		}
		notes[c.RomID] = list
	}
	now := time.Now().UnixMilli()
	var running []*Contract
	for _, c := range contracts {
		for _, n := range notes[c.RomID] {
			c.applyNote(n)
		}
		if c.Active(now) {
			running = append(running, c)
		}
		logger.Info("Contract", "id", c.ID, "game", c.Game, "invited", len(c.invited()), "answered", len(c.Answers),
			"notes", len(notes[c.RomID]), "cancelled_by", c.CancelledBy, "start", c.Start(), "end", c.End(), "now", now)
	}
	sort.SliceStable(running, func(i, j int) bool { return running[i].End() < running[j].End() })
	logger.Info("Contracts", "collections", len(collections), "contracts", len(contracts), "running", len(running))

	me, key := ReadRAFile(raFile)
	ra := RAWeb{Key: key}
	var b strings.Builder
	withProgress := "0"
	if key != "" {
		withProgress = "1"
	}
	fmt.Fprintf(&b, "#\t%d\t%s\t%s\n", now, withProgress, tsvField(me))
	for i, c := range running {
		start, end := c.Start(), c.End()
		fmt.Fprintf(&b, "C\t%d\t%s\t%s\t%s\t%d\t%d\t%s\t%d\t%d\n", c.ID, tsvField(c.Game), tsvField(c.Platform),
			tsvField(c.Reward), start, end, tsvField(strings.Join(c.Participants(), ", ")), c.RomID, c.RAGameID)
		if key == "" || c.RAGameID == 0 {
			continue
		}
		s.Events.Stage("contracts", fmt.Sprintf("Progress in %s (%d of %d)", c.Game, i+1, len(running)))
		var standings []Standing
		for _, p := range c.Participants() {
			all, err := ra.achievements(ctx, p, c.RAGameID)
			if err != nil {
				logger.Warn("Could not read RetroAchievements progress", "user", p, "error", err)
				s.Events.Info("RetroAchievements: %v", err)
				continue
			}
			standings = append(standings, standingOf(p, all, start, end, ra.presence(ctx, p, c.RAGameID)))
		}
		sortStandings(standings)
		for _, st := range standings {
			finished := "0"
			if st.Finished {
				finished = "1"
			}
			fmt.Fprintf(&b, "S\t%d\t%s\t%d\t%d\t%s\t%s\t%s\n", c.ID, tsvField(st.User), st.Score, st.Total, st.Unit, finished, tsvField(st.Presence))
		}
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, ContractsFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	s.Events.Result("contracts", strconv.Itoa(len(running)))
	return nil
}

// RAComment is one comment on an achievement.
type RAComment struct {
	User string `json:"User"`
	When string `json:"Submitted"`
	Text string `json:"CommentText"`
}

func (r RAWeb) comments(ctx context.Context, achievement int) ([]RAComment, error) {
	var o struct {
		Results []RAComment `json:"Results"`
	}
	err := r.get(ctx, "API_GetComments", url.Values{"i": {strconv.Itoa(achievement)}, "t": {"2"}, "c": {"100"}}, &o)
	return o.Results, err
}

// AchievementComments writes the comments on an achievement to out, newest
// first, one a line: <user> TAB <date> TAB <text>. It needs the web API key
// from retroachievements.txt; it does not need RomM.
func AchievementComments(ctx context.Context, events *Events, raFile string, achievement int, out string) error {
	_, key := ReadRAFile(raFile)
	if key == "" {
		return fmt.Errorf("add your RetroAchievements web API key to retroachievements.txt (web api key: YOURKEY) to read comments")
	}
	events.Stage("comments", "Reading comments")
	list, err := RAWeb{Key: key}.comments(ctx, achievement)
	if err != nil {
		return err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].When > list[j].When })
	var b strings.Builder
	for _, c := range list {
		when := c.When
		if len(when) >= 10 {
			when = when[:10]
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\n", tsvField(c.User), tsvField(when), tsvField(c.Text))
	}
	tmp := out + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		return err
	}
	events.Result("comments", strconv.Itoa(len(list)))
	return nil
}

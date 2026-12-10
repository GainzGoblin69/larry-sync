package headless

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"grout/romm"
)

func note(user, answer string, contract int, at string, extra string) romm.RomNote {
	return romm.RomNote{Content: "Accepted.\n\n" + contractMarker + `{"contract":` + itoa(contract) + `,"user":"` + user + `","answer":"` + answer + `"` + extra + `}`, CreatedAt: at}
}

func itoa(n int) string { return string(rune('0'+n/10%10)) + string(rune('0'+n%10)) }

func TestContractRunsOnceEveryoneHasAnswered(t *testing.T) {
	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	desc := "RomM TV contract: a vs b.\n\n" + contractMarker +
		`{"v":2,"creator":"Alice","players":["Alice","Bob","Cy"],"romId":7,"raGameId":228,"game":"Super Mario World","platform":"snes","created":` +
		formatInt(created) + `,"duration":604800000,"reward":"Pizza"}`
	c := parseContract(42, desc)
	if c == nil {
		t.Fatal("not read as a contract")
	}
	if c.Active(created + 1) {
		t.Fatal("running before anyone answered")
	}
	// newest first, as RomM gives them: Bob changed his mind to accept
	for _, n := range []romm.RomNote{
		note("cy", "decline", 42, "2026-12-02T10:00:00+00:00", ""),
		note("Bob", "accept", 42, "2026-12-01T13:00:00.123456+00:00", ""),
		note("Bob", "decline", 42, "2026-12-01T12:30:00+00:00", ""),
		note("Bob", "accept", 41, "2026-12-01T12:10:00+00:00", ""), // another contract
	} {
		c.applyNote(n)
	}
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC).UnixMilli()
	if c.Start() != start || c.End() != start+604800000 {
		t.Fatalf("start %d end %d", c.Start(), c.End())
	}
	if got := c.Participants(); len(got) != 2 || got[1] != "Bob" {
		t.Fatalf("participants %v", got)
	}
	if !c.Active(start+1) || c.Active(c.End()) {
		t.Fatal("wrong running window")
	}

	won := start + 3600_000
	c.applyNote(note("bob", "won", 42, "2026-12-02T11:00:00+00:00", `,"at":`+formatInt(won)))
	if c.WonBy != "Bob" || c.End() != won || c.Active(won+1) {
		t.Fatalf("an early win should end it: won by %q end %d", c.WonBy, c.End())
	}

	c2 := parseContract(42, desc)
	c2.applyNote(note("Bob", "accept", 42, "2026-12-01T13:00:00+00:00", ""))
	c2.applyNote(note("Cy", "accept", 42, "2026-12-01T13:00:00+00:00", ""))
	c2.applyNote(note("alice", "cancel", 42, "2026-12-01T14:00:00+00:00", ""))
	if c2.Active(start) {
		t.Fatal("a called-off contract is not running")
	}
}

func formatInt(n int64) string {
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func str(s string) *string { return &s }

func TestStandingCountsMilestonesDuringTheContract(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).UnixMilli()
	end := start + 7*24*3600_000
	all := []raAchievement{
		{Points: 5, TypeLower: str("progression"), DateEarned: str("2026-12-01 10:00:00")}, // before: not counted
		{Points: 5, TypeLower: str("progression"), DateEarnedHardcore: str("2026-12-03 10:00:00")},
		{Points: 10, TypeLower: str("win_condition")},
		{Points: 25, DateEarned: str("2026-12-03 11:00:00")},
	}
	s := standingOf("Bob", all, start, end, "World 2")
	if s.Unit != "milestones" || s.Score != 1 || s.Total != 3 || s.Finished {
		t.Fatalf("%+v", s)
	}
	all[2].DateEarned = str("2026-12-04 09:00:00")
	if s = standingOf("Bob", all, start, end, ""); !s.Finished || s.Score != 2 {
		t.Fatalf("should have finished: %+v", s)
	}

	// no milestones in the set: points
	s = standingOf("Cy", []raAchievement{{Points: 10, DateEarned: str("2026-12-03 10:00:00")}, {Points: 5}}, start, end, "")
	if s.Unit != "points" || s.Score != 10 || s.Total != 15 {
		t.Fatalf("%+v", s)
	}

	list := []Standing{{User: "a", Score: 1}, {User: "b", Score: 2}, {User: "c", Score: 0, Finished: true, FinishAt: 5}}
	sortStandings(list)
	if list[0].User != "c" || list[1].User != "b" {
		t.Fatalf("order %v", list)
	}
}

func TestReadRAFileFindsTheWebAPIKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retroachievements.txt")
	os.WriteFile(path, []byte("# comment: no\nusername: GainzGoblin\npassword: hunter2\nWeb API key = abc123\n"), 0o644)
	user, key := ReadRAFile(path)
	if user != "GainzGoblin" || key != "abc123" {
		t.Fatalf("%q %q", user, key)
	}
}

func TestAchievementCommentsNewestFirst(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("y") != "k" || r.URL.Query().Get("i") != "9" || r.URL.Query().Get("t") != "2" {
			http.Error(w, "bad", 400)
			return
		}
		w.Write([]byte(`{"Count":2,"Results":[{"User":"old","Submitted":"2020-01-02T03:04:05.000000Z","CommentText":"first\nline"},{"User":"new","Submitted":"2024-05-06T00:00:00.000000Z","CommentText":"tip"}]}`))
	}))
	defer server.Close()
	list, err := RAWeb{Key: "k", Base: server.URL + "/"}.comments(context.Background(), 9)
	if err != nil || len(list) != 2 || list[0].User != "old" {
		t.Fatalf("%v %v", list, err)
	}
}

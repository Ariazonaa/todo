package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	failSubs  = "CREATE TRIGGER boom BEFORE UPDATE OF done ON tasks WHEN NEW.parent_id IS NOT NULL BEGIN SELECT RAISE(ABORT, 'boom'); END"
	failStats = "CREATE TRIGGER boom BEFORE INSERT ON stats BEGIN SELECT RAISE(ABORT, 'boom'); END"
)

func mustExec(t *testing.T, s *server, q string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// Completing a parent, its subtasks and the counter is one step: a failing
// subtask or stats statement used to be ignored, leaving a done parent with
// open subtasks behind a 200.
func TestCompleteIsAtomic(t *testing.T) {
	for name, trigger := range map[string]string{"subtasks": failSubs, "stats": failStats} {
		t.Run(name, func(t *testing.T) {
			s := testServer(t)
			p := mustCreate(t, s, `{"title":"Eltern"}`)
			sub := mustCreate(t, s, fmt.Sprintf(`{"title":"Sub","parent_id":%d}`, p.ID))
			mustExec(t, s, trigger)
			rec := call(t, s.handleCompleteTask, "POST", "/", nil, "id", fmt.Sprint(p.ID))
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("abhaken: %d %s, erwartet 500", rec.Code, rec.Body)
			}
			if taskByID(t, s, p.ID).Done || taskByID(t, s, sub.ID).Done {
				t.Error("nach dem Fehler ist etwas erledigt")
			}
			if n := statToday(t, s); n != 0 {
				t.Errorf("Statistik %d, erwartet 0", n)
			}
			// The connection is free again and a retry works
			mustExec(t, s, "DROP TRIGGER boom")
			if rec := call(t, s.handleCompleteTask, "POST", "/", nil, "id", fmt.Sprint(p.ID)); rec.Code != http.StatusOK {
				t.Fatalf("zweiter Versuch: %d %s", rec.Code, rec.Body)
			}
			if !taskByID(t, s, p.ID).Done || !taskByID(t, s, sub.ID).Done || statToday(t, s) != 2 {
				t.Errorf("zweiter Versuch unvollständig, Statistik %d", statToday(t, s))
			}
		})
	}
}

func TestCompleteRecurringIsAtomic(t *testing.T) {
	for name, trigger := range map[string]string{"subtasks": failSubs, "stats": failStats} {
		t.Run(name, func(t *testing.T) {
			s := testServer(t)
			today := s.nowFor(testUID).Format(dateFmt)
			p := mustCreate(t, s, fmt.Sprintf(`{"title":"Putzen","due_date":%q,"recurrence":"weekly"}`, today))
			sub := mustCreate(t, s, fmt.Sprintf(`{"title":"Bad","due_date":%q,"parent_id":%d}`, today, p.ID))
			mustExec(t, s, "UPDATE tasks SET done = 1, completed_at = 'z' WHERE id = ?", sub.ID)
			mustExec(t, s, trigger)
			body := fmt.Sprintf(`{"expected_due_date":%q}`, today)
			complete := func() int {
				return call(t, s.handleCompleteTask, "POST", "/", strings.NewReader(body), "id", fmt.Sprint(p.ID)).Code
			}
			if code := complete(); code != http.StatusInternalServerError {
				t.Errorf("abhaken: %d, erwartet 500", code)
			}
			if got := taskByID(t, s, p.ID); *got.DueDate != today {
				t.Errorf("Eltern-Task ist auf %s vorgerückt", *got.DueDate)
			}
			if got := taskByID(t, s, sub.ID); !got.Done || *got.DueDate != today {
				t.Errorf("Unteraufgabe verändert: %+v", got)
			}
			if n := statToday(t, s); n != 0 {
				t.Errorf("Statistik %d, erwartet 0", n)
			}
			mustExec(t, s, "DROP TRIGGER boom")
			for range 2 { // the second one is a double tap: 200, nothing moves
				if code := complete(); code != http.StatusOK {
					t.Fatalf("abhaken: %d", code)
				}
			}
			next, _ := nextOccurrence(today, "weekly", today)
			if got := taskByID(t, s, p.ID); *got.DueDate != next {
				t.Errorf("Eltern-Task am %s, erwartet %s", *got.DueDate, next)
			}
			if got := taskByID(t, s, sub.ID); got.Done || *got.DueDate != next {
				t.Errorf("Unteraufgabe nicht zurückgesetzt: %+v", got)
			}
			if n := statToday(t, s); n != 1 {
				t.Errorf("Statistik %d, erwartet 1", n)
			}
		})
	}
}

// A done parent with an open subtask (legacy data): completing it again still
// completes the subtask and counts only that. With a stale expected_due_date
// it's a 409, and the connection must be free afterwards.
func TestCompleteDoneParent(t *testing.T) {
	s := testServer(t)
	p := mustCreate(t, s, `{"title":"Eltern","due_date":"2026-03-01"}`)
	sub := mustCreate(t, s, fmt.Sprintf(`{"title":"Sub","parent_id":%d}`, p.ID))
	mustExec(t, s, "UPDATE tasks SET done = 1, completed_at = 'z' WHERE id = ?", p.ID)
	for _, due := range []string{"2026-03-01", "2026-02-01"} {
		rec := call(t, s.handleCompleteTask, "POST", "/", strings.NewReader(fmt.Sprintf(`{"expected_due_date":%q}`, due)), "id", fmt.Sprint(p.ID))
		if rec.Code != http.StatusConflict || taskByID(t, s, sub.ID).Done {
			t.Fatalf("erwartet %s: %d %s", due, rec.Code, rec.Body)
		}
	}
	for range 2 {
		if rec := call(t, s.handleCompleteTask, "POST", "/", nil, "id", fmt.Sprint(p.ID)); rec.Code != http.StatusOK {
			t.Fatalf("abhaken: %d %s", rec.Code, rec.Body)
		}
		if got := taskByID(t, s, p.ID); *got.CompletedAt != "z" {
			t.Fatal("Erledigt-Zeitpunkt des Eltern-Tasks überschrieben")
		}
		if !taskByID(t, s, sub.ID).Done || statToday(t, s) != 1 {
			t.Fatalf("Unteraufgabe offen oder Statistik %d statt 1", statToday(t, s))
		}
	}
}

// titlesOf: what uid sees, in display order; parent 0 = top level.
func titlesOf(t *testing.T, s *server, uid, parent int64) string {
	t.Helper()
	var got struct {
		Tasks []Task `json:"tasks"`
	}
	json.Unmarshal(callAs(t, uid, s.handleListTasks, "GET", "/", nil).Body.Bytes(), &got)
	var titles []string
	for _, task := range got.Tasks {
		if (task.ParentID == nil && parent == 0) || (task.ParentID != nil && *task.ParentID == parent) {
			titles = append(titles, task.Title)
		}
	}
	return strings.Join(titles, " ")
}

func reorder(t *testing.T, s *server, uid int64, ids ...int64) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"ids": ids})
	if rec := callAs(t, uid, s.handleReorder, "PUT", "/", strings.NewReader(string(body))); rec.Code != http.StatusNoContent {
		t.Fatalf("umsortieren: %d %s", rec.Code, rec.Body)
	}
}

func wantOrder(t *testing.T, s *server, uid, parent int64, want string) {
	t.Helper()
	if got := titlesOf(t, s, uid, parent); got != want {
		t.Errorf("Reihenfolge %q, erwartet %q", got, want)
	}
}

// createTasks creates one task per title; lowercase ones go into list.
func createTasks(t *testing.T, s *server, list int64, titles string) map[string]int64 {
	t.Helper()
	ids := map[string]int64{}
	for _, title := range strings.Fields(titles) {
		body := fmt.Sprintf(`{"title":%q}`, title)
		if title == strings.ToLower(title) {
			body = fmt.Sprintf(`{"title":%q,"list_id":%d}`, title, list)
		}
		ids[title] = mustCreate(t, s, body).ID
	}
	return ids
}

// The client sends only the tasks it shows (one section, maybe one list). They
// used to be renumbered from 10, jumping ahead of everything not sent.
func TestReorderKeepsUnsentTasksInPlace(t *testing.T) {
	s := testServer(t)
	zwei := mustList(t, s, "Zwei").ID
	id := createTasks(t, s, zwei, "A C b")
	reorder(t, s, testUID, id["b"])
	wantOrder(t, s, testUID, 0, "A C b")

	id = createTasks(t, s, zwei, "d E f G h")
	mustExec(t, s, "CREATE TABLE writes (id INTEGER)")
	mustExec(t, s, "CREATE TRIGGER count_writes AFTER UPDATE OF sort_order ON tasks BEGIN INSERT INTO writes VALUES (NEW.id); END")
	reorder(t, s, testUID, id["h"], id["f"], id["d"])
	wantOrder(t, s, testUID, 0, "A C b h E f G d")
	var n int
	s.db.QueryRow("SELECT COUNT(*) FROM writes").Scan(&n)
	if n != 2 {
		t.Errorf("%d Zeilen geschrieben, erwartet 2 (f bleibt)", n)
	}
}

// The old numbering left equal sort_order values behind (order then: id).
func TestReorderWithTies(t *testing.T) {
	for _, c := range []struct {
		name  string
		order map[string]int64
		send  string
		want  string
	}{
		{"all equal", map[string]int64{"A": 10, "b": 10, "C": 10, "d": 10, "E": 10}, "d b", "A d C b E"},
		{"sent tie with each other", map[string]int64{"A": 5, "b": 10, "C": 20, "d": 10, "E": 30}, "d b", "A d b C E"},
		{"tie with unsent", map[string]int64{"A": 10, "b": 10, "C": 20, "d": 20, "E": 20}, "d b", "A d C b E"},
		{"zero and negative", map[string]int64{"A": -5, "b": 0, "C": 0, "d": 0, "E": 1}, "d b", "A d C b E"},
		{"unchanged order", map[string]int64{"A": 10, "b": 10, "C": 10, "d": 10, "E": 10}, "b d", "A b C d E"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := testServer(t)
			id := createTasks(t, s, mustList(t, s, "Zwei").ID, "A b C d E")
			for title, o := range c.order {
				mustExec(t, s, "UPDATE tasks SET sort_order = ? WHERE id = ?", o, id[title])
			}
			var ids []int64
			for _, title := range strings.Fields(c.send) {
				ids = append(ids, id[title])
			}
			reorder(t, s, testUID, ids...)
			wantOrder(t, s, testUID, 0, c.want)
		})
	}
}

func TestReorderSubtasks(t *testing.T) {
	s := testServer(t)
	id := createTasks(t, s, 0, "P Q")
	subs := map[string]int64{}
	for _, title := range []string{"x", "y", "z"} {
		subs[title] = mustCreate(t, s, fmt.Sprintf(`{"title":%q,"parent_id":%d}`, title, id["P"])).ID
	}
	// Subtasks count from 10 as well: the same values as P and Q are no tie.
	before := taskByID(t, s, id["Q"]).SortOrder
	reorder(t, s, testUID, subs["z"], subs["x"], subs["y"])
	wantOrder(t, s, testUID, id["P"], "z x y")
	wantOrder(t, s, testUID, 0, "P Q")

	mustExec(t, s, "UPDATE tasks SET sort_order = 10 WHERE parent_id = ?", id["P"]) // x y z
	reorder(t, s, testUID, subs["y"], subs["x"])
	wantOrder(t, s, testUID, id["P"], "y x z")
	if got := taskByID(t, s, id["Q"]).SortOrder; got != before {
		t.Errorf("Umsortieren der Unteraufgaben hat Q verschoben: %d → %d", before, got)
	}
}

// IDs the user can't see are ignored and take no slot; in a shared list the
// member can reorder, and the owner sees the new order.
func TestReorderForeignAndShared(t *testing.T) {
	s := testServer(t)
	bea := mustUser(t, s, "Bea")
	haus := mustList(t, s, "Haushalt").ID
	id := createTasks(t, s, haus, "A b C d E")
	share(t, s, testUID, haus, bea)
	own := mustCreateAs(t, s, bea, `{"title":"B1"}`).ID

	reorder(t, s, bea, id["d"], id["A"], 999999, id["b"])
	wantOrder(t, s, testUID, 0, "A d C b E")
	wantOrder(t, s, bea, 0, "d b B1")
	if !slices.Equal([]int64{taskByID(t, s, id["A"]).SortOrder, taskByID(t, s, id["d"]).SortOrder}, []int64{10, 20}) {
		t.Error("fremde ID hat einen Platz belegt")
	}

	// Ties force a renumbering: it must not touch the owner's private tasks.
	mustExec(t, s, "UPDATE tasks SET sort_order = 30 WHERE id IN (?, ?)", id["b"], id["d"])
	reorder(t, s, bea, own, id["d"], id["b"])
	wantOrder(t, s, bea, 0, "B1 d b")
	for title, want := range map[string]int64{"A": 10, "C": 30, "E": 50} {
		if got := taskByID(t, s, id[title]).SortOrder; got != want {
			t.Errorf("%s: sort_order %d, erwartet %d", title, got, want)
		}
	}
}

// At the account's task limit, with every value tied (the worst case).
func TestReorderManyTasks(t *testing.T) {
	s := testServer(t)
	first := mustCreate(t, s, `{"title":"erste"}`)
	mustExec(t, s, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) "+
		"INSERT INTO tasks (title, created_at, list_id, sort_order) SELECT 't', 'z', ?, ? FROM n", maxTasksPerOwner-1, first.ListID, first.SortOrder)
	var ids []int64
	for i := range int64(1000) {
		ids = append(ids, first.ID+1000-i)
	}
	reorder(t, s, testUID, ids...)
	var got []int64
	rows, err := s.db.Query("SELECT id FROM tasks ORDER BY sort_order, id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		got = append(got, id)
	}
	if len(got) != maxTasksPerOwner || got[0] != first.ID || !slices.Equal(got[1:1001], ids) || got[1001] != first.ID+1001 {
		t.Fatal("falsche Reihenfolge")
	}
}

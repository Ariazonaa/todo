package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// sharedWithBea: the admin's list "Haushalt" with one task, shared with Bea.
func sharedWithBea(t *testing.T, s *server) (bea int64, haus List, foreign Task) {
	t.Helper()
	bea = mustUser(t, s, "Bea")
	haus = mustList(t, s, "Haushalt")
	if rec := share(t, s, testUID, haus.ID, bea); rec.Code != http.StatusNoContent {
		t.Fatalf("teilen: %d %s", rec.Code, rec.Body)
	}
	return bea, haus, mustCreate(t, s, fmt.Sprintf(`{"title":"Müll","list_id":%d}`, haus.ID))
}

func mustLink(t *testing.T, s *server, uid, a, b int64) {
	t.Helper()
	if err := linkTasks(s.db, uid, a, b); err != nil {
		t.Fatal(err)
	}
	a, b = normalizePair(a, b)
	var n int
	if s.db.QueryRow("SELECT COUNT(*) FROM links WHERE a = ? AND b = ?", a, b).Scan(&n); n != 1 {
		t.Fatalf("Verknüpfung %d-%d nicht angelegt", a, b)
	}
}

func exportAs(t *testing.T, s *server, uid int64) exportData {
	t.Helper()
	rec := callAs(t, uid, s.handleExport, "GET", "/", nil)
	var data exportData
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("Export: %v", err)
	}
	return data
}

func mustImportAs(t *testing.T, s *server, uid int64, data exportData) {
	t.Helper()
	if rec := postImportAs(t, s, uid, data); rec.Code != http.StatusNoContent {
		t.Fatalf("Import: %d %s", rec.Code, rec.Body)
	}
}

// linkedTitles: the titles of the tasks linked to id, sorted.
func linkedTitles(t *testing.T, s *server, id int64) string {
	t.Helper()
	var got string
	if err := s.db.QueryRow(`SELECT COALESCE(group_concat(title, ','), '') FROM (SELECT title FROM tasks WHERE id IN
		(SELECT b FROM links WHERE a = ?1 UNION SELECT a FROM links WHERE b = ?1) ORDER BY title)`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

func countLinks(t *testing.T, s *server) (n int) {
	t.Helper()
	if err := s.db.QueryRow("SELECT COUNT(*) FROM links").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The import dropped the links between the own tasks and tasks in lists
// others share with the importer: they aren't in the backup.
func TestImportKeepsLinksIntoSharedLists(t *testing.T) {
	s := testServer(t)
	bea := mustUser(t, s, "Bea")
	before := mustCreateAs(t, s, bea, `{"title":"davor"}`) // lower ID than the shared task: end a
	haus := mustList(t, s, "Haushalt")
	share(t, s, testUID, haus.ID, bea)
	foreign := mustCreate(t, s, fmt.Sprintf(`{"title":"Müll","list_id":%d}`, haus.ID))
	after := mustCreateAs(t, s, bea, `{"title":"danach"}`) // higher ID: end b
	mustLink(t, s, bea, before.ID, foreign.ID)
	mustLink(t, s, bea, after.ID, foreign.ID)
	mustLink(t, s, bea, before.ID, after.ID)
	data := exportAs(t, s, bea)
	// Edited after the backup: still the same task
	s.db.Exec("UPDATE tasks SET title = 'umbenannt' WHERE id = ?", before.ID)
	s.db.Exec("UPDATE tasks SET created_at = '2026-01-01T00:00:00Z' WHERE id = ?", before.ID)
	for i := range data.Tasks {
		if data.Tasks[i].ID == before.ID {
			data.Tasks[i].CreatedAt = "2026-01-01T00:00:00Z"
		}
	}
	mustImportAs(t, s, bea, data)
	if got := linkedTitles(t, s, foreign.ID); got != "danach,davor" {
		t.Fatalf("Verknüpfungen nach dem Import: %q", got)
	}
	if n := countLinks(t, s); n != 3 {
		t.Fatalf("%d Verknüpfungen, erwartet 3", n)
	}
}

// Backup IDs from another instance collide with unrelated tasks here: no
// link may move over to those.
func TestImportDoesNotCarryLinksToUnrelatedTasks(t *testing.T) {
	const stamp = "2026-01-01T00:00:00Z"
	for name, c := range map[string]struct {
		live, backup string // created_at
		sameStamp    bool   // a second backup task has the same created_at
		title        string
		want         string
	}{
		"other created_at":            {live: stamp, backup: "2025-06-01T00:00:00Z", title: "Beas"},
		"same second, other title":    {live: stamp, backup: stamp, sameStamp: true, title: "Fremd"},
		"same second, same title":     {live: stamp, backup: stamp, sameStamp: true, title: "Beas", want: "Beas"},
		"broken stamp, other title":   {live: "z", backup: "z", title: "Fremd"},
		"broken stamp, same title":    {live: "z", backup: "z", title: "Beas", want: "Beas"},
		"broken stamp only in backup": {live: stamp, backup: "z", title: "Beas"},
	} {
		t.Run(name, func(t *testing.T) {
			s := testServer(t)
			bea, _, foreign := sharedWithBea(t, s)
			own := mustCreateAs(t, s, bea, `{"title":"Beas"}`)
			s.db.Exec("UPDATE tasks SET created_at = ? WHERE id = ?", c.live, own.ID)
			mustLink(t, s, bea, own.ID, foreign.ID)
			data := exportData{Tasks: []exportTask{{ID: own.ID, Title: c.title, CreatedAt: c.backup}}}
			if c.sameStamp {
				data.Tasks = append(data.Tasks, exportTask{ID: own.ID + 1000, Title: "Nachbar", CreatedAt: c.backup})
			}
			mustImportAs(t, s, bea, data)
			if got := linkedTitles(t, s, foreign.ID); got != c.want {
				t.Fatalf("verknüpft mit %q, erwartet %q", got, c.want)
			}
			if c.want == "" && countLinks(t, s) != 0 {
				t.Fatal("verwaiste Verknüpfung")
			}
		})
	}
}

// The import ends the sharing of the own lists: links of members to tasks in
// there go, nobody could see or remove them afterwards.
func TestImportDropsMembersLinksToOwnSharedList(t *testing.T) {
	s := testServer(t)
	bea, _, task := sharedWithBea(t, s)
	beas := mustCreateAs(t, s, bea, `{"title":"Beas"}`)
	mustLink(t, s, bea, beas.ID, task.ID)
	mustImportAs(t, s, testUID, exportAs(t, s, testUID))
	if n := countLinks(t, s); n != 0 {
		t.Fatalf("%d Verknüpfungen, erwartet 0", n)
	}
}

// Only an accepted share counts: a link into a list the importer no longer
// sees isn't carried over.
func TestImportDropsLinksIntoInvisibleLists(t *testing.T) {
	s := testServer(t)
	bea, haus, foreign := sharedWithBea(t, s)
	own := mustCreateAs(t, s, bea, `{"title":"Beas"}`)
	mustLink(t, s, bea, own.ID, foreign.ID)
	s.db.Exec("UPDATE list_members SET accepted_at = NULL WHERE list_id = ?", haus.ID)
	mustImportAs(t, s, bea, exportAs(t, s, bea))
	if n := countLinks(t, s); n != 0 {
		t.Fatalf("%d Verknüpfungen, erwartet 0", n)
	}
}

// A task missing from the backup takes its links along.
func TestImportDropsLinksOfTasksNotInBackup(t *testing.T) {
	s := testServer(t)
	bea, _, foreign := sharedWithBea(t, s)
	mustCreateAs(t, s, bea, `{"title":"alt"}`)
	data := exportAs(t, s, bea)
	later := mustCreateAs(t, s, bea, `{"title":"nach dem Backup"}`)
	mustLink(t, s, bea, later.ID, foreign.ID)
	mustImportAs(t, s, bea, data)
	if n := countLinks(t, s); n != 0 {
		t.Fatalf("%d Verknüpfungen, erwartet 0", n)
	}
}

// Links from the backup count toward maxLinksPerTask, carried-over ones only
// fill what's left.
func TestImportCarriedLinksRespectLimit(t *testing.T) {
	s := testServer(t)
	bea, haus, foreign := sharedWithBea(t, s)
	second := mustCreate(t, s, fmt.Sprintf(`{"title":"Spülen","list_id":%d}`, haus.ID))
	own := mustCreateAs(t, s, bea, `{"title":"Knoten"}`)
	mustLink(t, s, bea, own.ID, foreign.ID)
	mustLink(t, s, bea, own.ID, second.ID)
	data := exportAs(t, s, bea)
	for i := range int64(maxLinksPerTask - 1) {
		id := own.ID + 1000 + i
		data.Tasks = append(data.Tasks, exportTask{ID: id, Title: fmt.Sprint(i), CreatedAt: "2026-01-01T00:00:00Z"})
		data.Links = append(data.Links, [2]int64{own.ID, id})
	}
	mustImportAs(t, s, bea, data)
	if n := countLinks(t, s); n != maxLinksPerTask {
		t.Fatalf("%d Verknüpfungen, erwartet %d", n, maxLinksPerTask)
	}
	if a, b := linkedTitles(t, s, foreign.ID), linkedTitles(t, s, second.ID); a != "Knoten" || b != "" {
		t.Fatalf("übernommen: %q / %q, erwartet nur die erste", a, b)
	}
}

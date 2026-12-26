package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// exportTask contains all columns including internal state (sort_order; the
// exporting user's reminder timestamps as reminded_at/
// push_reminded_at), so a restore is truly lossless.
type exportTask struct {
	ID             int64    `json:"id"`
	Title          string   `json:"title"`
	DueDate        *string  `json:"due_date"`
	DueTime        *string  `json:"due_time"`
	Recurrence     string   `json:"recurrence"`
	Done           bool     `json:"done"`
	CreatedAt      string   `json:"created_at"`
	CompletedAt    *string  `json:"completed_at"`
	RemindedAt     *string  `json:"reminded_at"`
	PushRemindedAt optStamp `json:"push_reminded_at"`
	ParentID       *int64   `json:"parent_id"`
	Note           string   `json:"note"`
	Pinned         bool     `json:"pinned"`
	InProgress     bool     `json:"in_progress"`
	Priority       int      `json:"priority"`
	ListID         int64    `json:"list_id"`
	SortOrder      int64    `json:"sort_order"`
}

// optStamp is a nullable timestamp that remembers whether the backup had the
// field at all: backups from before web push lack push_reminded_at, newer
// ones write null for "never pushed".
type optStamp struct {
	set bool
	v   *string
}

func (o *optStamp) UnmarshalJSON(b []byte) error {
	o.set = true
	return json.Unmarshal(b, &o.v)
}

func (o optStamp) MarshalJSON() ([]byte, error) { return json.Marshal(o.v) }

type exportList struct {
	ID        int64   `json:"id"`
	Name      *string `json:"name"`
	IsDefault bool    `json:"is_default"`
}

// exportAttachment: []byte is automatically base64-encoded by encoding/json
type exportAttachment struct {
	ID        int64  `json:"id"`
	TaskID    int64  `json:"task_id"`
	Mime      string `json:"mime"`
	CreatedAt string `json:"created_at"`
	Data      []byte `json:"data"`
}

type exportData struct {
	ExportedAt  string             `json:"exported_at"`
	Lists       []exportList       `json:"lists"`
	Tasks       []exportTask       `json:"tasks"`
	Links       [][2]int64         `json:"links"`
	Stats       map[string]int     `json:"stats"`
	Attachments []exportAttachment `json:"attachments"`
	Settings    appSettings        `json:"settings"`
}

// exportLinksQuery: links between the own tasks. Unary plus as in
// attachLinks (n×n PK seeks otherwise).
const exportLinksQuery = "SELECT a, b FROM links WHERE a IN (SELECT id FROM tasks WHERE list_id " + ownedLists + ") AND +b IN (SELECT id FROM tasks WHERE list_id " + ownedLists + ")"

// foreignLinksQuery: links between an own task (first column) and a task the
// person sees in somebody else's list, with what identifies the own task.
// Unary plus as in attachLinks (n×n PK seeks otherwise).
const (
	foreignLinksQuery = "SELECT l.own, l.other, t.created_at, t.title FROM (" +
		"SELECT a AS own, b AS other FROM links WHERE a IN (" + foreignLinksOwn + ") AND +b IN (" + foreignLinksOther + ") UNION ALL " +
		"SELECT b, a FROM links WHERE b IN (" + foreignLinksOwn + ") AND +a IN (" + foreignLinksOther + ")" +
		") l JOIN tasks t ON t.id = l.own ORDER BY l.own, l.other"
	foreignLinksOwn   = "SELECT id FROM tasks WHERE list_id " + ownedLists
	foreignLinksOther = visibleTaskIDs + " AND list_id NOT " + ownedLists
)

// foreignLink: a link from an own task to one in a list shared with the person.
type foreignLink struct {
	own, other       int64
	createdAt, title string // of the own task, as stored
}

// foreignLinks reads them all before returning: with one DB connection no
// cursor may stay open while the import's transaction goes on.
func foreignLinks(tx *sql.Tx, uid int64) ([]foreignLink, error) {
	rows, err := tx.Query(foreignLinksQuery, uid, uid, uid, uid, uid, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []foreignLink
	for rows.Next() {
		var l foreignLink
		if err := rows.Scan(&l.own, &l.other, &l.createdAt, &l.title); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// exportSlots: one backup per person at a time, two overall — each holds
// the person's tasks in memory until they're written out, then one image
// at a time.
var exportSlots = newWaitSlots(1, 2)

func (s *server) handleExport(w http.ResponseWriter, r *http.Request) {
	// Only own data: own lists (ownedLists — shared lists belong to their
	// owner), their tasks, links between them, images, stats.
	uid := userID(r)
	release, ok := exportSlots.acquire(r.Context(), uid)
	if !ok {
		return // client gone while waiting
	}
	defer release()
	data := exportData{
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Tasks:      []exportTask{},
		Links:      [][2]int64{},
		Stats:      map[string]int{},
		Settings:   s.store.get(userID(r)),
	}
	// Never the webhook URL: it's a credential for the Discord channel
	// (maskWebhook), and a backup gets passed around and lies in Downloads.
	data.Settings.WebhookURL = ""
	lists, err := listLists(s.db, userID(r))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	for _, l := range lists {
		data.Lists = append(data.Lists, exportList{ID: l.ID, Name: l.Name, IsDefault: l.IsDefault})
	}
	// Reminder timestamps: the exporting user's own, only for the current
	// due date (older ones are meaningless).
	stamp := func(ch string) string {
		return "(SELECT sent_at FROM task_reminders r WHERE r.task_id = tasks.id AND r.user_id = ? AND r.channel = '" + ch +
			"' AND r.due = tasks.due_date || ' ' || tasks.due_time)"
	}
	rows, err := s.db.Query("SELECT id, title, due_date, due_time, recurrence, done, created_at, completed_at, "+stamp(chDiscord)+", "+stamp(chPush)+
		", parent_id, note, pinned, in_progress, sort_order, priority, COALESCE(list_id, 0) FROM tasks WHERE list_id "+ownedLists, uid, uid, uid)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	for rows.Next() {
		var t exportTask
		var done, pinned, inProgress int
		if err := rows.Scan(&t.ID, &t.Title, &t.DueDate, &t.DueTime, &t.Recurrence, &done, &t.CreatedAt, &t.CompletedAt, &t.RemindedAt, &t.PushRemindedAt.v, &t.ParentID, &t.Note, &pinned, &inProgress, &t.SortOrder, &t.Priority, &t.ListID); err != nil {
			rows.Close()
			writeError(w, r, http.StatusInternalServerError, "error.internal")
			return
		}
		t.Done = done != 0
		t.Pinned = pinned != 0
		t.InProgress = inProgress != 0
		data.Tasks = append(data.Tasks, t)
	}
	// A backup must be complete — abort hard on read errors
	if err := rows.Err(); err != nil {
		rows.Close()
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	rows.Close()
	own := "SELECT id FROM tasks WHERE list_id " + ownedLists
	lrows, err := s.db.Query(exportLinksQuery, uid, uid)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	for lrows.Next() {
		var a, b int64
		if err := lrows.Scan(&a, &b); err != nil {
			lrows.Close()
			writeError(w, r, http.StatusInternalServerError, "error.internal")
			return
		}
		data.Links = append(data.Links, [2]int64{a, b})
	}
	if err := lrows.Err(); err != nil {
		lrows.Close()
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	lrows.Close()
	srows, err := s.db.Query("SELECT date, done FROM stats WHERE user_id = ?", userID(r))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	for srows.Next() {
		var d string
		var n int
		if err := srows.Scan(&d, &n); err != nil {
			srows.Close()
			writeError(w, r, http.StatusInternalServerError, "error.internal")
			return
		}
		data.Stats[d] = n
	}
	if err := srows.Err(); err != nil {
		srows.Close()
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	srows.Close()
	// Images make up nearly the entire size. They're streamed out one at a time, each
	// with its own short query: an open cursor would hold the single
	// DB connection for the entire duration of the download, and a
	// fully assembled backup would sit entirely (plus base64) in memory.
	var attIDs []int64
	arows, err := s.db.Query("SELECT id FROM attachments WHERE task_id IN ("+own+") ORDER BY id", uid)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	for arows.Next() {
		var id int64
		if err := arows.Scan(&id); err != nil {
			arows.Close()
			writeError(w, r, http.StatusInternalServerError, "error.internal")
			return
		}
		attIDs = append(attIDs, id)
	}
	if err := arows.Err(); err != nil {
		arows.Close()
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	arows.Close()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=\"todo-backup-%s.json\"", s.nowFor(userID(r)).Format(dateFmt)))
	// Written value by value (jsonStream), in exportData's field order. A
	// write error means: client gone — then stop silently.
	js := newJSONStream(w, time.Time{}) // a backup may take its time
	js.raw(`{"exported_at":`)
	js.value(data.ExportedAt)
	js.raw(`,"lists":`)
	js.value(data.Lists)
	js.raw(`,"tasks":[`)
	for i := range data.Tasks {
		if i > 0 {
			js.raw(",")
		}
		js.value(&data.Tasks[i])
	}
	js.raw(`],"links":[`)
	for i, l := range data.Links {
		if i > 0 {
			js.raw(",")
		}
		js.value(l)
	}
	js.raw(`],"stats":`)
	js.value(data.Stats)
	// The images can take a while to download — the tasks needn't stay in
	// memory meanwhile.
	data.Tasks, data.Links = nil, nil
	js.raw(`,"attachments":[`)
	first := true
	for _, id := range attIDs {
		if js.err != nil {
			return
		}
		var a exportAttachment
		err := s.db.QueryRow("SELECT id, task_id, mime, created_at, data FROM attachments WHERE id = ? AND task_id IN ("+own+")", id, uid).
			Scan(&a.ID, &a.TaskID, &a.Mime, &a.CreatedAt, &a.Data)
		if errors.Is(err, sql.ErrNoRows) {
			continue // deleted during the export
		}
		if err != nil {
			// The response is already underway: abort the connection so the browser
			// shows an error instead of saving an incomplete backup.
			panic(http.ErrAbortHandler)
		}
		if !first {
			js.raw(",")
		}
		first = false
		js.value(a)
	}
	js.raw(`],"settings":`)
	js.value(data.Settings)
	js.raw("}\n")
	_ = js.flush() // last write attempt; client gone is not a server error
}

// handleImport replaces the entire data set with the backup
// (tasks, links, stats; settings only if they're valid).
// Upper bounds for numbers from a backup. Real-world values are orders of magnitude
// below these; anything higher would break the app later: MAX(sort_order)+10
// would overflow int64, and IDs beyond 2^53 can't be represented exactly by
// JavaScript — such a task would no longer be addressable in the browser.
const (
	maxImportID        = 1<<53 - 1
	maxImportSortOrder = 1 << 40
	maxImportStatDay   = 1_000_000
)

// Upper bound for a backup. The import only needs memory for one
// image at a time (readImport) — the limit protects disk space, not RAM.
// Must match client_max_body_size in deploy/nginx.
const maxImportBytes = 2 << 30

// One import per person at a time (they stage their images under their own
// ID), and at most two overall — each needs ~200 MB at its peak. A slow
// upload of one person no longer blocks everyone else's.
var (
	userImports = newUserSlots(1)
	importSlots = make(chan struct{}, 2)
)

// handleImport replaces all of the person's data — with a stolen session
// cookie alone that would be both a wipe and (via the backup's webhook)
// a lasting leak, hence a fresh login, checked before the upload.
func (s *server) handleImport(w http.ResponseWriter, r *http.Request) {
	if !s.requireFreshAuth(w, r) {
		return
	}
	uid := userID(r)
	if !userImports.acquire(uid) {
		writeError(w, r, http.StatusConflict, "error.import_running")
		return
	}
	defer userImports.release(uid)
	select {
	case importSlots <- struct{}{}:
		defer func() { <-importSlots }()
	default:
		writeError(w, r, http.StatusServiceUnavailable, "error.import_busy")
		return
	}
	extendReadDeadline(w, time.Hour) // up to 2 GB, even over a slow connection
	if _, err := s.db.Exec("DELETE FROM import_attachments WHERE user_id = ?", uid); err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	defer s.db.Exec("DELETE FROM import_attachments WHERE user_id = ?", uid)
	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes)
	data, err := s.readImport(r.Body, uid)
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			writeError(w, r, http.StatusRequestEntityTooLarge, "error.backup_too_big")
			return
		}
		if _, dbErr := errors.AsType[stageError](err); dbErr {
			writeError(w, r, http.StatusInternalServerError, "error.import_failed")
			return
		}
		if _, tooLong := errors.AsType[fieldTooLongError](err); tooLong {
			writeError(w, r, http.StatusBadRequest, "error.backup.too_long")
			return
		}
		if errors.Is(err, errStorageLimit) {
			writeError(w, r, http.StatusConflict, "error.storage_limit", "n", maxAttachmentBytesPerOwner>>20)
			return
		}
		if tooMany, ok := errors.AsType[tooManyError](err); ok {
			writeError(w, r, http.StatusBadRequest, "error.backup_too_many", "what", tooMany.what)
			return
		}
		writeError(w, r, http.StatusBadRequest, "error.backup_invalid")
		return
	}
	// A backup is a foreign file, not trusted state: everything
	// the API checks when creating a task must be checked here just the same. Otherwise
	// values could end up in the DB that no handler could ever produce — e.g. an
	// unknown recurrence that makes checking off the task permanently fail with 500.
	lists, knownLists, defaultList, ok := importLists(data.Lists)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "error.backup.lists")
		return
	}
	ids := map[int64]bool{}
	byID := map[int64]exportTask{}
	// created_at as the backup has it (before the repair below), and how many
	// of its tasks share it: tells whether a backup ID means the live task.
	stamps := map[int64]string{}
	stampCount := map[string]int{}
	importedAt := time.Now().UTC().Format(time.RFC3339)
	for i := range data.Tasks {
		t := &data.Tasks[i]
		t.Title = strings.TrimSpace(cleanTitle(t.Title))
		t.Note = cleanNote(t.Note)
		if t.ID <= 0 || t.ID > maxImportID || t.Title == "" {
			writeError(w, r, http.StatusBadRequest, "error.backup.no_id")
			return
		}
		if t.SortOrder < -maxImportSortOrder || t.SortOrder > maxImportSortOrder {
			writeError(w, r, http.StatusBadRequest, "error.backup.order")
			return
		}
		if ids[t.ID] {
			writeError(w, r, http.StatusBadRequest, "error.backup.dup_id")
			return
		}
		if utf8.RuneCountInString(t.Title) > maxTitleLen || utf8.RuneCountInString(t.Note) > maxNoteLen {
			writeError(w, r, http.StatusBadRequest, "error.backup.too_long")
			return
		}
		switch t.Recurrence {
		case "", "daily", "weekly", "monthly":
		default:
			writeError(w, r, http.StatusBadRequest, "error.backup.recurrence")
			return
		}
		if t.Priority < 0 || t.Priority > 3 {
			writeError(w, r, http.StatusBadRequest, "error.backup.priority")
			return
		}
		// Due dates are lexically comparable wall-clock time strings —
		// a different format breaks sorting, the digest, and reminders.
		if t.DueDate != nil {
			if _, err := time.Parse(dateFmt, *t.DueDate); err != nil {
				writeError(w, r, http.StatusBadRequest, "error.backup.date")
				return
			}
		}
		if t.DueTime != nil {
			parsed, err := time.Parse("15:04", *t.DueTime)
			if err != nil {
				writeError(w, r, http.StatusBadRequest, "error.backup.time")
				return
			}
			// normalized like the API: Go also accepts "9:30", which would break
			// the lexical wall-clock comparisons (overdue, pings)
			norm := parsed.Format("15:04")
			t.DueTime = &norm
		}
		if t.DueTime != nil && t.DueDate == nil {
			writeError(w, r, http.StatusBadRequest, "error.backup.time_no_date")
			return
		}
		// Straighten out combinations the API would never produce, instead of
		// rejecting them — otherwise e.g. a recurring subtask would behave
		// completely differently from any other when checked off.
		if t.DueDate == nil {
			t.Recurrence = ""
		}
		if t.ParentID != nil {
			t.Recurrence = ""
			t.Pinned = false
			t.InProgress = false
		}
		// Timestamps are compared as RFC 3339 strings (auto-archive, "done"
		// order): a broken one would archive a task at once ("0") or never
		// ("z"). Repaired rather than rejected — they're not worth losing a backup over.
		stamps[t.ID] = t.CreatedAt
		stampCount[t.CreatedAt]++
		t.CreatedAt = normStamp(t.CreatedAt, importedAt)
		if t.CompletedAt != nil {
			c := normStamp(*t.CompletedAt, importedAt)
			t.CompletedAt = &c
		}
		if t.Done && t.CompletedAt == nil {
			t.CompletedAt = &importedAt
		}
		if !t.Done {
			t.CompletedAt = nil
		}
		switch {
		case len(data.Lists) == 0 || t.ListID == 0:
			t.ListID = defaultList
		case !knownLists[t.ListID]:
			writeError(w, r, http.StatusBadRequest, "error.backup.lists")
			return
		}
		ids[t.ID] = true
		byID[t.ID] = *t
	}
	for i := range data.Tasks {
		t := &data.Tasks[i]
		if t.ParentID == nil {
			continue
		}
		parent, ok := byID[*t.ParentID]
		if !ok || *t.ParentID == t.ID {
			writeError(w, r, http.StatusBadRequest, "error.backup.orphan")
			return
		}
		// Subtasks only go one level deep — the UI can neither display nor
		// resolve deeper nesting.
		if parent.ParentID != nil {
			writeError(w, r, http.StatusBadRequest, "error.backup.nested")
			return
		}
		t.ListID = parent.ListID // as in the API: subtasks follow their parent task
	}
	// Members of the lists the import replaces: after the write they're
	// no longer in list_access, but still need to reload.
	formerMembers := userIDs(s.db, "SELECT user_id FROM list_members WHERE list_id IN (SELECT id FROM lists WHERE owner_id = ? AND is_default = 0)", userID(r))
	tx, err := s.db.Begin()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.internal")
		return
	}
	// Replaces only the own data and assigns new IDs: IDs are instance-wide,
	// the ones from the backup would collide with other users'.
	restore := func() error {
		// Not in the backup, so the import would lose them. Links of other
		// members to the own shared lists aren't among these: the sharing ends
		// here, and nobody could see or remove them afterwards.
		carry, err := foreignLinks(tx, uid)
		if err != nil {
			return err
		}
		own := "SELECT id FROM tasks WHERE list_id " + ownedLists
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"DELETE FROM links WHERE a IN (" + own + ") OR b IN (" + own + ")", []any{uid, uid}},
			{"DELETE FROM attachments WHERE task_id IN (" + own + ")", []any{uid}},
			{"DELETE FROM tasks WHERE list_id " + ownedLists, []any{uid}},
			{"DELETE FROM list_members WHERE list_id IN (SELECT id FROM lists WHERE owner_id = ? AND is_default = 0)", []any{uid}},
			{"DELETE FROM lists WHERE owner_id = ? AND is_default = 0", []any{uid}},
			{"DELETE FROM stats WHERE user_id = ?", []any{uid}},
			{"CREATE TEMP TABLE IF NOT EXISTS import_task_map (old INTEGER PRIMARY KEY, new INTEGER NOT NULL)", nil},
			{"DELETE FROM import_task_map", nil},
		} {
			if _, err := tx.Exec(q.sql, q.args...); err != nil {
				return err
			}
		}
		// Lists: the backup's default list becomes the own default list
		// (same ID, name from the backup), the rest get new IDs.
		var ownDefault int64
		if err := tx.QueryRow("SELECT id FROM lists WHERE owner_id = ? AND is_default = 1", uid).Scan(&ownDefault); err != nil {
			return err
		}
		now := time.Now().UTC().Format(time.RFC3339)
		listMap := map[int64]int64{}
		for _, l := range lists {
			var key *string
			if l.Name != nil {
				k := listKey(*l.Name)
				key = &k
			}
			if l.IsDefault {
				if _, err := tx.Exec("UPDATE lists SET name = ?, name_key = ? WHERE id = ?", l.Name, key, ownDefault); err != nil {
					return err
				}
				listMap[l.ID] = ownDefault
				continue
			}
			res, err := tx.Exec("INSERT INTO lists (owner_id, name, name_key, is_default, created_at) VALUES (?, ?, ?, 0, ?)", uid, l.Name, key, now)
			if err != nil {
				return err
			}
			if listMap[l.ID], err = res.LastInsertId(); err != nil {
				return err
			}
		}
		// Tasks: top-level ones first, then the subtasks (their parent ID
		// is already in the map by then).
		taskMap := map[int64]int64{}
		insert := func(t exportTask) error {
			// Backups from before web push don't know this field: fall back to
			// the Discord state, otherwise push would re-report everything old.
			pushed := t.PushRemindedAt.v
			if !t.PushRemindedAt.set {
				pushed = t.RemindedAt
			}
			var parent, completedBy any
			if t.ParentID != nil {
				parent = taskMap[*t.ParentID]
			}
			if t.Done {
				completedBy = uid // their stats come along in the same backup
			}
			res, err := tx.Exec(
				"INSERT INTO tasks (title, due_date, due_time, recurrence, done, created_at, completed_at, parent_id, note, pinned, in_progress, sort_order, priority, list_id, completed_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
				t.Title, t.DueDate, t.DueTime, t.Recurrence, boolInt(t.Done), t.CreatedAt, t.CompletedAt, parent, t.Note, boolInt(t.Pinned), boolInt(t.InProgress), t.SortOrder, t.Priority, listMap[t.ListID], completedBy)
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			// Timestamps become rows for the importing user, for the due date
			// from the backup.
			if t.DueDate != nil && t.DueTime != nil {
				for _, st := range []struct {
					ch string
					at *string
				}{{chDiscord, t.RemindedAt}, {chPush, pushed}} {
					if st.at == nil {
						continue
					}
					if _, err := tx.Exec("INSERT INTO task_reminders (task_id, user_id, channel, due, sent_at) VALUES (?, ?, ?, ?, ?)",
						id, uid, st.ch, *t.DueDate+" "+*t.DueTime, *st.at); err != nil {
						return err
					}
				}
			}
			taskMap[t.ID] = id
			_, err = tx.Exec("INSERT INTO import_task_map (old, new) VALUES (?, ?)", t.ID, id)
			return err
		}
		for _, sub := range []bool{false, true} {
			for _, t := range data.Tasks {
				if (t.ParentID != nil) == sub {
					if err := insert(t); err != nil {
						return err
					}
				}
			}
		}
		// As in the API: an open subtask has an open parent task
		// (reopenParentOf) — otherwise it would sit invisibly in the collapsed "Done" section.
		if _, err := tx.Exec("UPDATE tasks SET done = 0, completed_at = NULL, completed_by = NULL WHERE done = 1 AND list_id "+ownedLists+" AND id IN "+
			"(SELECT parent_id FROM tasks WHERE done = 0 AND parent_id IS NOT NULL)", uid); err != nil {
			return err
		}
		for _, l := range data.Links {
			if !ids[l[0]] || !ids[l[1]] || l[0] == l[1] {
				continue
			}
			a, b := normalizePair(taskMap[l[0]], taskMap[l[1]])
			if _, err := tx.Exec("INSERT OR IGNORE INTO links (a, b) VALUES (?, ?)", a, b); err != nil {
				return err
			}
		}
		for _, l := range carry {
			// Only if the backup's task is the live one: from another instance
			// the same ID is an unrelated task. The title may have been edited
			// since, so it only decides where created_at can't: several tasks
			// from the same second, or a broken value.
			stamp, ok := stamps[l.own]
			if !ok || stamp != l.createdAt {
				continue
			}
			if (stampCount[stamp] > 1 || normStamp(stamp, "") == "") && byID[l.own].Title != l.title {
				continue
			}
			// The other end only gets back what it had; the own one may have
			// more links in the backup than before. All of them are visible to
			// the importer, so a plain count matches visibleLinks.
			id := taskMap[l.own]
			a, b := normalizePair(id, l.other)
			if _, err := tx.Exec("INSERT OR IGNORE INTO links (a, b) SELECT ?, ? WHERE (SELECT COUNT(*) FROM links WHERE a = ? OR b = ?) < ?",
				a, b, id, id, maxLinksPerTask); err != nil {
				return err
			}
		}
		for d, n := range data.Stats {
			if _, err := time.Parse(dateFmt, d); err != nil || n < 0 || n > maxImportStatDay {
				continue // broken day counter: better to skip it than to distort the stats
			}
			if _, err := tx.Exec("INSERT INTO stats (user_id, date, done) VALUES (?, ?, ?)", uid, d, n); err != nil {
				return err
			}
		}
		// Images from the staging area (validated in stageAttachments), moved
		// to the new task IDs. Only for tasks from the backup and at most
		// maxAttachmentsPerTask per task in backup order — the
		// attachments_limit trigger would otherwise break the entire import with 500
		// instead of just dropping the overflow. Deliberately without the ID from the
		// backup: a new ID never collides with a URL the browser still associates
		// with a different image. The window function only looks at seq/task_id:
		// with the image data included, SQLite would sort all images in memory.
		_, err = tx.Exec(`INSERT INTO attachments (task_id, mime, created_at, data)
			SELECT m.new, i.mime, i.created_at, i.data FROM import_attachments i
			JOIN import_task_map m ON m.old = i.task_id
			WHERE i.seq IN (
				SELECT seq FROM (
					SELECT seq, ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY seq) AS n
					FROM import_attachments WHERE user_id = ? AND task_id IN (SELECT old FROM import_task_map)
				) WHERE n <= ?
			) ORDER BY i.seq`, uid, maxAttachmentsPerTask)
		return err
	}
	if err := restore(); err != nil {
		tx.Rollback()
		writeError(w, r, http.StatusInternalServerError, "error.import_failed")
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, r, http.StatusInternalServerError, "error.import_failed")
		return
	}
	// Only adopt settings if they pass validation. A
	// webhook URL that's already set stays: it determines where task titles go, and
	// a file shouldn't be able to silently change that. Only a fresh instance
	// without a webhook gets the one from the backup.
	if cur := s.store.get(userID(r)).WebhookURL; cur != "" {
		data.Settings.WebhookURL = cur
	}
	if validateSettings(data.Settings) == nil {
		err := s.store.save(userID(r), data.Settings)
		// Old backups don't have a language: then the configured one stays.
		if err == nil && data.Settings.Language != "" {
			err = s.store.saveLanguage(userID(r), data.Settings.Language)
		}
		if err != nil {
			s.changed(userID(r), formerMembers...)
			writeError(w, r, http.StatusInternalServerError, "error.import_settings")
			return
		}
	}
	s.changed(userID(r), formerMembers...)
	w.WriteHeader(http.StatusNoContent)
}

// normStamp returns s in the stored form (RFC 3339, UTC, whole seconds), or
// fallback if it isn't a timestamp: "+02:00" or fractions would compare wrong
// as strings.
func normStamp(s, fallback string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return fallback
	}
	return t.UTC().Format(time.RFC3339)
}

// elemLimit caps how much of the body a single JSON element may take:
// json.Decoder buffers an element whole before decoding it, so one huge
// image or note would otherwise take memory up to the body limit (and two
// imports at once twice that). reset is called before every element.
type elemLimit struct {
	r      io.Reader
	n, max int64
}

var errElementTooLarge = errors.New("backup element too large")

func (l *elemLimit) Read(p []byte) (int, error) {
	if l.n > l.max {
		return 0, errElementTooLarge
	}
	// Never more than one byte past the limit in one go: a reader that hands
	// out megabytes per call would otherwise trip the limit on a small
	// element that merely straddles two reads.
	if room := l.max - l.n + 1; int64(len(p)) > room {
		p = p[:room]
	}
	k, err := l.r.Read(p)
	l.n += int64(k)
	return k, err
}

// reset starts a new element that may take up to max bytes.
func (l *elemLimit) reset(max int64) { l.n, l.max = 0, max }

const (
	// maxImportElement: the largest image as base64 plus room for its other fields.
	maxImportElement = maxAttachmentSize/3*4 + 1<<20
	// maxImportSmallElement: everything that isn't an image — a task at full
	// length (title and note, every character escaped as a surrogate pair) is
	// ~70 KB.
	maxImportSmallElement = 256 << 10
)

// fieldTooLongError: a task's title or note is longer than the API allows.
type fieldTooLongError struct{}

func (fieldTooLongError) Error() string { return "title or note too long" }

// stageError: a DB error while staging, not a broken backup.
type stageError struct{ err error }

func (e stageError) Error() string { return e.err.Error() }
func (e stageError) Unwrap() error { return e.err }

// readImport reads a backup without loading it entirely into memory: everything
// except the images is small (maxImportSmallElement per element, title and
// note checked as each task is read — checked only afterwards, the tasks sat
// in memory up to the body limit) and gets decoded normally, the images go
// into the staging area one at a time, in total at most
// maxAttachmentBytesPerOwner. Field names are matched case-insensitively,
// as encoding/json does; unknown fields are skipped.
func (s *server) readImport(body io.Reader, uid int64) (exportData, error) {
	var data exportData
	lim := &elemLimit{r: body, max: maxImportSmallElement}
	dec := json.NewDecoder(lim)
	var staged int64 // image bytes in the staging area
	if tok, err := dec.Token(); err != nil {
		return data, err
	} else if d, ok := tok.(json.Delim); !ok || d != '{' {
		return data, errors.New("not a JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return data, err
		}
		key, _ := tok.(string)
		lim.reset(maxImportSmallElement)
		switch strings.ToLower(key) {
		case "attachments":
			err = s.stageAttachments(dec, lim, uid, &staged)
		case "exported_at":
			err = dec.Decode(&data.ExportedAt)
		case "lists":
			data.Lists, err = decodeList[exportList](dec, lim, maxLists, "lists", nil)
		case "tasks":
			data.Tasks, err = decodeList(dec, lim, maxImportTasks, "tasks", cleanTaskText)
		case "links":
			data.Links, err = decodeList[[2]int64](dec, lim, maxImportLinks, "links", nil)
		case "stats":
			data.Stats, err = decodeStats(dec, lim)
		case "settings":
			err = dec.Decode(&data.Settings)
		default:
			// Skipped, never kept: an unknown field may be as large as an image.
			lim.reset(maxImportElement)
			var skip json.RawMessage
			err = dec.Decode(&skip)
		}
		if err != nil {
			return data, err
		}
	}
	_, err := dec.Token() // '}'
	return data, err
}

// cleanTaskText normalizes a task's title and note as the API does and
// rejects what's too long for it.
func cleanTaskText(t *exportTask) error {
	t.Title = strings.TrimSpace(cleanTitle(t.Title))
	t.Note = cleanNote(t.Note)
	if utf8.RuneCountInString(t.Title) > maxTitleLen || utf8.RuneCountInString(t.Note) > maxNoteLen {
		return fieldTooLongError{}
	}
	return nil
}

// stageAttachments puts the backup's images into the staging area. staged
// counts their bytes across the whole backup: more than an owner may hold
// (errStorageLimit) would make the next export too large to import again.
func (s *server) stageAttachments(dec *json.Decoder, lim *elemLimit, uid int64, staged *int64) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil // "attachments": null
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errors.New("attachments is not a list")
	}
	for dec.More() {
		var a exportAttachment
		lim.reset(maxImportElement)
		if err := dec.Decode(&a); err != nil {
			return err
		}
		// The mime type ends up as the Content-Type when the browser fetches it —
		// unchecked, a "text/html" attachment would be stored XSS on the app's own
		// origin. Anything outside the image whitelist gets rejected, as does anything
		// larger than an upload is ever allowed to be.
		if len(a.Data) == 0 || len(a.Data) > maxAttachmentSize || !allowedImageMimes[a.Mime] {
			continue
		}
		if *staged += int64(len(a.Data)); *staged > maxAttachmentBytesPerOwner {
			return errStorageLimit
		}
		if _, err := s.db.Exec("INSERT INTO import_attachments (user_id, task_id, mime, created_at, data) VALUES (?, ?, ?, ?, ?)",
			uid, a.TaskID, a.Mime, normStamp(a.CreatedAt, time.Now().UTC().Format(time.RFC3339)), a.Data); err != nil {
			return stageError{err}
		}
	}
	_, err = dec.Token() // ']'
	return err
}

// Upper bounds for the number of entries, checked element by element: a
// huge list aborts this way before it's fully loaded into memory. A single
// element is capped by elemLimit; the length of individual fields (title,
// note) is checked by the import after decoding. Real data sets are orders of
// magnitude below these limits.
const (
	// Also maxTasksPerOwner: 10,000 tasks at full length (title and note,
	// up to 4 bytes per character) are ~220 MB in memory — as much as a
	// backup holds while it's written out, and a list load for every owner
	// whose lists it shows (exportSlots, taskLoads).
	maxImportTasks = 10_000
	maxImportLinks = 1_000_000
	maxImportStats = 100_000 // days, ~270 years
)

type tooManyError struct{ what string } // what: field in the backup ("tasks", "links", "stats")

func (e tooManyError) Error() string { return "too many " + e.what }

// decodeList reads a JSON list element by element (null = empty). check, if
// given, sees each element before it's kept.
func decodeList[T any](dec *json.Decoder, lim *elemLimit, max int, what string, check func(*T) error) ([]T, error) {
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, fmt.Errorf("%s is not a list", what)
	}
	var out []T
	for dec.More() {
		if len(out) >= max {
			return nil, tooManyError{what}
		}
		var v T
		lim.reset(maxImportSmallElement)
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if check != nil {
			if err := check(&v); err != nil {
				return nil, err
			}
		}
		out = append(out, v)
	}
	_, err = dec.Token() // ']'
	return out, err
}

// decodeStats reads the stats object {"YYYY-MM-DD": n} entry by entry. Keys
// that can't be a day are dropped right away (the import would skip them
// anyway) instead of being kept at whatever length they have.
func decodeStats(dec *json.Decoder, lim *elemLimit) (map[string]int, error) {
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("stats is not an object")
	}
	out := map[string]int{}
	for dec.More() {
		if len(out) >= maxImportStats {
			return nil, tooManyError{"stats"}
		}
		lim.reset(maxImportSmallElement)
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := k.(string)
		var n int
		if err := dec.Decode(&n); err != nil {
			return nil, err
		}
		if len(key) == len(dateFmt) {
			out[key] = n
		}
	}
	_, err = dec.Token() // '}'
	return out, err
}

// importLists validates a backup's lists. Without lists (a backup from
// before lists existed), there's a default list with ID 1. Otherwise: exactly one
// default list, unique IDs and names, only the default list is nameless.
func importLists(in []exportList) (out []exportList, known map[int64]bool, defaultID int64, ok bool) {
	if len(in) == 0 {
		return []exportList{{ID: 1, IsDefault: true}}, map[int64]bool{1: true}, 1, true
	}
	known = map[int64]bool{}
	names := map[string]bool{}
	for _, l := range in {
		if l.ID <= 0 || l.ID > maxImportID || known[l.ID] {
			return nil, nil, 0, false
		}
		known[l.ID] = true
		if l.IsDefault {
			if defaultID != 0 {
				return nil, nil, 0, false
			}
			defaultID = l.ID
		}
		if l.Name == nil {
			if !l.IsDefault {
				return nil, nil, 0, false
			}
		} else {
			name, err := listName(*l.Name)
			if err != nil || names[listKey(name)] {
				return nil, nil, 0, false
			}
			names[listKey(name)] = true
			l.Name = &name
		}
		out = append(out, l)
	}
	if defaultID == 0 {
		return nil, nil, 0, false
	}
	return out, known, defaultID, true
}

package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// Quick add works out "today" and "tomorrow" in the browser. It needs the
// account's timezone for that: the server judges due dates in it, no matter
// where the browser is.
func TestTaskListCarriesTimezone(t *testing.T) {
	s := testServer(t)
	for _, tz := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		cfg := s.store.get(testUID)
		cfg.TZ = tz
		if err := s.store.save(testUID, cfg); err != nil {
			t.Fatal(err)
		}
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Today string `json:"today"`
			TZ    string `json:"tz"`
		}
		before := time.Now().In(loc).Format(dateFmt)
		rec := call(t, s.handleListTasks, http.MethodGet, "/", nil)
		after := time.Now().In(loc).Format(dateFmt)
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.TZ != tz || (got.Today != before && got.Today != after) {
			t.Errorf("tz=%q today=%q, erwartet %q %q", got.TZ, got.Today, tz, after)
		}
	}
}

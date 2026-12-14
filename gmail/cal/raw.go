package cal

import (
	"bytes"
	"context"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav/caldav"
)

// RawObject is one stored calendar object: its server path and its ICS
// text exactly as the server returned it.
type RawObject struct {
	Path string `json:"path"`
	ETag string `json:"etag,omitempty"`
	ICS  string `json:"ics"`
}

// RawEvent is what the server holds for one event id, fetched two ways:
// directly at the path docket writes to, and by a time-range query that
// returns the server's own path for each object.
type RawEvent struct {
	Get      *RawObject  `json:"get,omitempty"`
	GetError string      `json:"get_error,omitempty"`
	Query    []RawObject `json:"query"`
}

// ShowRaw returns the stored data behind id, for diagnosing writes the
// server accepts but doesn't apply.
func ShowRaw(ctx context.Context, client *caldav.Client, calendarID, id string, loc *time.Location) (*RawEvent, error) {
	uid, occStart, err := parseEventID(id, loc)
	if err != nil {
		return nil, err
	}

	raw := &RawEvent{Query: []RawObject{}}
	if obj, err := client.GetCalendarObject(ctx, eventObjectPath(calendarID, uid)); err != nil {
		raw.GetError = err.Error()
	} else {
		raw.Get = rawObject(obj)
	}

	const window = 25 * time.Hour
	objs, err := queryObjects(ctx, client, calendarID, occStart.Add(-window), occStart.Add(window))
	if err != nil {
		return nil, err
	}
	for i := range objs {
		if objs[i].Data == nil {
			continue
		}
		for _, e := range objs[i].Data.Events() {
			if u, _ := e.Props.Text(ical.PropUID); u == uid {
				raw.Query = append(raw.Query, *rawObject(&objs[i]))
				break
			}
		}
	}
	return raw, nil
}

func rawObject(obj *caldav.CalendarObject) *RawObject {
	var buf bytes.Buffer
	if obj.Data != nil {
		_ = ical.NewEncoder(&buf).Encode(obj.Data)
	}
	return &RawObject{Path: obj.Path, ETag: obj.ETag, ICS: buf.String()}
}

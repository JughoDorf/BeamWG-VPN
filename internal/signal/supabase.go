package signal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// supabase stores messages in a Postgres table through the Supabase REST
// API (PostgREST). Create the table with:
//
//	create table beamwg_signal (
//	  id bigint generated always as identity primary key,
//	  topic text not null check (length(topic) <= 64),
//	  data text not null check (length(data) <= 4096),
//	  created_at timestamptz not null default now()
//	);
//	create index on beamwg_signal (topic, id);
//	alter table beamwg_signal enable row level security;
//	create policy beamwg_insert on beamwg_signal for insert to anon with check (true);
//	create policy beamwg_select on beamwg_signal for select to anon using (true);
//	create policy beamwg_delete on beamwg_signal for delete to anon using (true);
type supabase struct {
	base   string
	key    string
	table  string
	client *http.Client
}

func newSupabase(u *url.URL, c *http.Client) (*supabase, error) {
	q := u.Query()
	key := q.Get("key")
	if key == "" {
		return nil, errors.New("supabase URL needs ?key=<anon key>")
	}
	table := q.Get("table")
	if table == "" {
		table = "beamwg_signal"
	}
	u.RawQuery = ""
	return &supabase{base: strings.TrimRight(u.String(), "/"), key: key, table: table, client: c}, nil
}

func (s *supabase) Name() string { return "supabase " + s.base }

func (s *supabase) do(ctx context.Context, method, query string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	u := s.base + "/rest/v1/" + s.table
	if query != "" {
		u += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("apikey", s.key)
	req.Header.Set("Authorization", "Bearer "+s.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Prefer", "return=minimal")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &HTTPError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func (s *supabase) Publish(ctx context.Context, topic, data string) error {
	if err := validTopic(topic); err != nil {
		return err
	}
	return s.do(ctx, http.MethodPost, "", map[string]string{"topic": topic, "data": data}, nil)
}

func (s *supabase) Poll(ctx context.Context, topic, cursor string, since time.Time) ([]Message, error) {
	if err := validTopic(topic); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("select", "id,data,created_at")
	q.Set("topic", "eq."+topic)
	q.Set("order", "id.asc")
	q.Set("limit", "100")
	if cursor != "" {
		if _, err := strconv.ParseInt(cursor, 10, 64); err != nil {
			return nil, fmt.Errorf("bad cursor %q", cursor)
		}
		q.Set("id", "gt."+cursor)
	} else {
		q.Set("created_at", "gt."+since.UTC().Format(time.RFC3339Nano))
	}
	var rows []struct {
		ID        int64     `json:"id"`
		Data      string    `json:"data"`
		CreatedAt time.Time `json:"created_at"`
	}
	if err := s.do(ctx, http.MethodGet, q.Encode(), nil, &rows); err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(rows))
	for _, r := range rows {
		out = append(out, Message{ID: strconv.FormatInt(r.ID, 10), Data: r.Data, Time: r.CreatedAt})
	}
	return out, nil
}

// Ack deletes consumed rows (requires the delete policy).
func (s *supabase) Ack(ctx context.Context, topic string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	q := url.Values{}
	q.Set("id", "in.("+strings.Join(ids, ",")+")")
	q.Set("topic", "eq."+topic)
	return s.do(ctx, http.MethodDelete, q.Encode(), nil, nil)
}

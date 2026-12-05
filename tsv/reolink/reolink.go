// Package reolink polls a Reolink camera's own detectors over its HTTP API
// (GetMdState for motion, GetAiState for person/vehicle/animal on models
// that support it), so events can be recorded without decoding video.
package reolink

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

type Client struct {
	Host, User, Pass string
	HTTP             *http.Client
	token            string
	expires          time.Time
}

type result struct {
	Code  int             `json:"code"`
	Value json.RawMessage `json:"value"`
	Error *struct {
		Detail  string `json:"detail"`
		RspCode int    `json:"rspCode"`
	} `json:"error"`
}

func (c *Client) call(ctx context.Context, cmd string, param any, out any) error {
	url := fmt.Sprintf("http://%s/cgi-bin/api.cgi?cmd=%s", c.Host, cmd)
	if cmd != "Login" {
		url += "&token=" + c.token
	}
	body, _ := json.Marshal([]map[string]any{{"cmd": cmd, "action": 0, "param": param}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var rs []result
	if err := json.NewDecoder(res.Body).Decode(&rs); err != nil {
		return err
	}
	if len(rs) == 0 {
		return fmt.Errorf("reolink %s: empty response", cmd)
	}
	if rs[0].Code != 0 {
		if rs[0].Error != nil {
			return &APIError{Cmd: cmd, Code: rs[0].Error.RspCode, Detail: rs[0].Error.Detail}
		}
		return fmt.Errorf("reolink %s: code %d", cmd, rs[0].Code)
	}
	if out != nil {
		return json.Unmarshal(rs[0].Value, out)
	}
	return nil
}

type APIError struct {
	Cmd    string
	Code   int
	Detail string
}

func (e *APIError) Error() string { return fmt.Sprintf("reolink %s: %s (%d)", e.Cmd, e.Detail, e.Code) }

func (c *Client) login(ctx context.Context) error {
	var v struct {
		Token struct {
			Name      string `json:"name"`
			LeaseTime int    `json:"leaseTime"`
		} `json:"Token"`
	}
	err := c.call(ctx, "Login", map[string]any{"User": map[string]any{"userName": c.User, "password": c.Pass}}, &v)
	if err != nil {
		return err
	}
	c.token = v.Token.Name
	c.expires = time.Now().Add(time.Duration(v.Token.LeaseTime)*time.Second - time.Minute)
	return nil
}

// authed runs a call, logging in first or again when the token lapses.
func (c *Client) authed(ctx context.Context, cmd string, param, out any) error {
	if c.token == "" || time.Now().After(c.expires) {
		if err := c.login(ctx); err != nil {
			return err
		}
	}
	err := c.call(ctx, cmd, param, out)
	if ae, ok := err.(*APIError); ok && (ae.Code == -6 || ae.Code == -5) { // invalid/expired token
		if err := c.login(ctx); err != nil {
			return err
		}
		err = c.call(ctx, cmd, param, out)
	}
	return err
}

// State is the set of detectors currently active, by name:
// "motion", "person", "vehicle", "animal".
type State map[string]bool

// Poll returns the current detector state.
func (c *Client) Poll(ctx context.Context, ai bool) (State, error) {
	st := State{}
	var md struct {
		State int `json:"state"`
	}
	if err := c.authed(ctx, "GetMdState", map[string]any{"channel": 0}, &md); err != nil {
		return nil, err
	}
	st["motion"] = md.State == 1
	if ai {
		var v map[string]json.RawMessage
		if err := c.authed(ctx, "GetAiState", map[string]any{"channel": 0}, &v); err != nil {
			return nil, err
		}
		for key, name := range map[string]string{"people": "person", "vehicle": "vehicle", "dog_cat": "animal"} {
			var s struct {
				AlarmState int `json:"alarm_state"`
				Support    int `json:"support"`
			}
			if raw, ok := v[key]; ok && json.Unmarshal(raw, &s) == nil && s.Support == 1 {
				st[name] = s.AlarmState == 1
			}
		}
	}
	return st, nil
}

// SupportsAI reports whether the camera answers GetAiState.
func (c *Client) SupportsAI(ctx context.Context) bool {
	var v map[string]json.RawMessage
	return c.authed(ctx, "GetAiState", map[string]any{"channel": 0}, &v) == nil
}

func (c *Client) Logout(ctx context.Context) {
	if c.token != "" {
		_ = c.call(ctx, "Logout", map[string]any{}, nil)
		c.token = ""
	}
}

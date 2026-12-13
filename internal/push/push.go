// Package push sends reminders to phones: Android through Firebase Cloud Messaging (HTTP v1),
// iOS through Expo's push service (which delivers with Apple's push service using the app's EAS credentials).
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// The app's Android notification channels and bundled tones (src/lib/notify.ts in the app).
const (
	AlarmChannel  = "dailyboard-alarm-v1"
	RemindChannel = "dailyboard-reminder-v1"
)

// Message is one notification for one phone.
type Message struct {
	Token string
	Title string
	Body  string
	Loud  bool // alarm tone and alarm channel
}

// Result says what happened to one message. Gone means the phone's token is no longer valid and the device should be removed.
type Result struct {
	Err  error
	Gone bool
}

// Sender delivers messages and returns one result per message, in order.
type Sender interface {
	Send(ctx context.Context, msgs []Message) []Result
}

// FCM sends with Firebase Cloud Messaging HTTP v1.
type FCM struct {
	ProjectID string
	BaseURL   string // https://fcm.googleapis.com
	Client    *http.Client
}

// NewFCM builds a sender from a service account key (JSON). The key needs the Firebase Cloud Messaging API enabled.
func NewFCM(ctx context.Context, serviceAccount []byte, projectID string) (*FCM, error) {
	creds, err := google.CredentialsFromJSON(ctx, serviceAccount, "https://www.googleapis.com/auth/firebase.messaging")
	if err != nil {
		return nil, fmt.Errorf("service account: %w", err)
	}
	if projectID == "" {
		projectID = creds.ProjectID
	}
	c := oauth2.NewClient(ctx, creds.TokenSource)
	c.Timeout = 15 * time.Second
	return &FCM{ProjectID: projectID, BaseURL: "https://fcm.googleapis.com", Client: c}, nil
}

type fcmError struct {
	Error struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Details []struct {
			ErrorCode string `json:"errorCode"`
		} `json:"details"`
	} `json:"error"`
}

// Send posts each message on its own (HTTP v1 has no batch call).
func (f *FCM) Send(ctx context.Context, msgs []Message) []Result {
	out := make([]Result, len(msgs))
	for i, m := range msgs {
		ch, sound := RemindChannel, "reminder"
		if m.Loud {
			ch, sound = AlarmChannel, "alarm"
		}
		body := map[string]any{"message": map[string]any{
			"token":        m.Token,
			"notification": map[string]string{"title": m.Title, "body": m.Body},
			"android": map[string]any{"priority": "HIGH", "notification": map[string]any{
				"channel_id": ch, "sound": sound, "default_vibrate_timings": true,
			}},
			"data": map[string]string{"source": "server"},
		}}
		b, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.BaseURL+"/v1/projects/"+f.ProjectID+"/messages:send", bytes.NewReader(b))
		if err != nil {
			out[i].Err = err
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := f.Client.Do(req)
		if err != nil {
			out[i].Err = err
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			continue
		}
		var e fcmError
		_ = json.Unmarshal(raw, &e)
		code := e.Error.Status
		for _, d := range e.Error.Details {
			if d.ErrorCode != "" {
				code = d.ErrorCode
			}
		}
		out[i].Err = fmt.Errorf("fcm %d %s: %s", res.StatusCode, code, e.Error.Message)
		// UNREGISTERED: the app was removed or the token changed. INVALID_ARGUMENT on a send is almost always a bad token.
		out[i].Gone = code == "UNREGISTERED" || code == "NOT_FOUND" || (code == "INVALID_ARGUMENT" && strings.Contains(strings.ToLower(e.Error.Message), "token"))
	}
	return out
}

// Expo sends through https://exp.host, in batches of up to 100.
type Expo struct {
	URL         string // https://exp.host/--/api/v2/push/send
	AccessToken string // optional, when "enhanced push security" is on in the Expo account
	Client      *http.Client
}

// NewExpo returns an Expo sender.
func NewExpo(accessToken string) *Expo {
	return &Expo{URL: "https://exp.host/--/api/v2/push/send", AccessToken: accessToken, Client: &http.Client{Timeout: 15 * time.Second}}
}

// Send posts the messages in batches.
func (x *Expo) Send(ctx context.Context, msgs []Message) []Result {
	out := make([]Result, len(msgs))
	for start := 0; start < len(msgs); start += 100 {
		end := min(start+100, len(msgs))
		x.batch(ctx, msgs[start:end], out[start:end])
	}
	return out
}

func (x *Expo) batch(ctx context.Context, msgs []Message, out []Result) {
	list := make([]map[string]any, len(msgs))
	for i, m := range msgs {
		ch, sound := RemindChannel, "reminder.wav"
		if m.Loud {
			ch, sound = AlarmChannel, "alarm.wav"
		}
		list[i] = map[string]any{"to": m.Token, "title": m.Title, "body": m.Body, "sound": sound, "channelId": ch, "priority": "high", "data": map[string]string{"source": "server"}}
	}
	b, _ := json.Marshal(list)
	fail := func(err error) {
		for i := range out {
			out[i].Err = err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, x.URL, bytes.NewReader(b))
	if err != nil {
		fail(err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if x.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+x.AccessToken)
	}
	res, err := x.Client.Do(req)
	if err != nil {
		fail(err)
		return
	}
	defer res.Body.Close()
	var r struct {
		Data []struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			Details struct {
				Error string `json:"error"`
			} `json:"details"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&r); err != nil || res.StatusCode != http.StatusOK {
		fail(fmt.Errorf("expo push status %d: %v", res.StatusCode, err))
		return
	}
	if len(r.Data) != len(msgs) {
		fail(errors.New("expo push: unexpected reply length"))
		return
	}
	for i, t := range r.Data {
		if t.Status == "ok" {
			continue
		}
		out[i].Err = fmt.Errorf("expo push %s: %s", t.Details.Error, t.Message)
		out[i].Gone = t.Details.Error == "DeviceNotRegistered"
	}
}

// Off is used when a push kind is not configured: every message fails without being sent.
type Off struct{ Why string }

// Send refuses every message.
func (o Off) Send(_ context.Context, msgs []Message) []Result {
	out := make([]Result, len(msgs))
	for i := range out {
		out[i].Err = errors.New(o.Why)
	}
	return out
}

// Package telegramcall is the "telegram_call" plugin: it makes a Telegram
// group a node of gocalis, one that somebody has to answer.
//
// The node's id is the plugin's. Say something to it, ask it something or put
// it in an intercom call, like any other node, and gocalis, logged in as a
// Telegram user, goes into the voice chat of the configured group (starting it
// when none runs) and waits there. The moment somebody of the group comes in,
// whatever was asked for happens: they hear what is said, are asked and
// listened to, or talk with the doorbell. When nobody comes in the ring time,
// it fails as "unanswered". gocalis leaves when they are gone, when an intercom
// call is over, or a little after the last thing it had to say, and closes the
// voice chat if it opened it.
//
// The use it is made for is a doorbell: when somebody rings, a flow starts an
// intercom call between the doorbell node and this one. The doorbell is left
// alone until somebody on Telegram answers.
//
// Only a user account can be in a voice chat (a bot cannot), so the plugin
// needs an api_id and api_hash from my.telegram.org and a login done once with
// `gocalis -plugin-setup <id>`.
package telegramcall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gocalis/internal/config"
	"gocalis/internal/plugin"
)

func init() {
	plugin.Register("telegram_call", func(cfg config.PluginConfig, host plugin.Host) (plugin.Plugin, error) {
		return New(cfg, host)
	})
}

// Settings is the plugin's part of the configuration.
type Settings struct {
	// APIID and APIHash identify the application to Telegram. They come from
	// https://my.telegram.org ("API development tools").
	APIID   int    `yaml:"api_id"`
	APIHash string `yaml:"api_hash"`
	// Phone is the number of the account gocalis logs in with, in
	// international form. Only the setup uses it; left out, the setup asks.
	Phone string `yaml:"phone"`
	// SessionFile is where the login is kept. Whoever has the file has the
	// account: keep it out of backups and repositories, and on a volume that
	// outlives the container.
	SessionFile string `yaml:"session_file"`
	// Chat is the group whose voice chat is the node: its @username, its
	// numeric id, or its exact title.
	Chat string `yaml:"chat"`
	// Title is given to a voice chat the plugin starts.
	Title string `yaml:"title"`
	// RingSeconds is how long gocalis waits in the voice chat for somebody to
	// come in before the turn that rang fails as unanswered.
	RingSeconds float64 `yaml:"ring_seconds"`
	// IdleSeconds is how long gocalis stays in an answered voice chat after a
	// tts, play or ask, in case another follows (the reply to an answer). An
	// intercom call hangs up when it is over.
	IdleSeconds float64 `yaml:"idle_seconds"`
	// StayWhileOccupied keeps gocalis in an answered voice chat for as long
	// as anybody of the group is in it: the end of a turn (idle_seconds) or of
	// an intercom call no longer takes it out, only everybody leaving, the
	// voice chat closing or "hangup". With a wake word on the plugin's node
	// (node.kws) whoever is there can go on giving commands, like in a room.
	StayWhileOccupied bool `yaml:"stay_while_occupied"`
	// Standby makes gocalis join the group's voice chat by itself, without
	// ringing, whenever somebody of the group is in it. It implies
	// stay_while_occupied: gocalis leaving while people are still there would
	// only have standby join them again.
	Standby bool `yaml:"standby"`
	// StandbyPollSeconds is how often standby looks at the group's voice chat
	// when Telegram does not report a change by itself. Default 10.
	StandbyPollSeconds float64 `yaml:"standby_poll_seconds"`
}

// stays tells whether an answered call stays while anybody is in the voice
// chat (stay_while_occupied, or standby, which implies it).
func (s Settings) stays() bool { return s.StayWhileOccupied || s.Standby }

const (
	defaultRingSeconds = 60
	// A tts, play or ask request lives five minutes at most, ring included.
	maxRingSeconds     = 240
	defaultIdleSeconds = 15
	maxIdleSeconds     = 300
	// Standby looks at the voice chat this often unless the settings say.
	defaultStandbyPollSeconds = 10
	maxStandbyPollSeconds     = 300
	// maxStandbyBackoff caps the wait after failed standby calls at
	// standbyEvery << maxStandbyBackoff.
	maxStandbyBackoff = 5
)

// connectFunc logs in to Telegram and calls ready with the account once it is
// usable. The connection lasts until ready returns, until ctx ends, or until it
// is lost for good, which ends the context ready was given. errNotLoggedIn
// means the session file holds no login.
type connectFunc func(ctx context.Context, ready func(ctx context.Context, api telegramAPI, account string) error) error

var errNotLoggedIn = errors.New("not logged in to Telegram")

// Plugin is one configured telegram_call plugin.
type Plugin struct {
	host     plugin.Host
	settings Settings
	connect  connectFunc
	newMedia func(heard sink) (media, error)
	// lookEvery is how often a call looks at who is in the voice chat when
	// Telegram does not report a change by itself.
	lookEvery time.Duration
	// standbyEvery is how often standby looks for people in the group's voice
	// chat when Telegram does not report a change by itself.
	standbyEvery time.Duration
	ringFor      time.Duration
	idleFor      time.Duration

	mu     sync.Mutex
	api    telegramAPI // nil while not connected
	detail string
	call   *call // the stay in the voice chat, from the ring until gocalis is out
	// declined is the voice chat gocalis was hung up from: standby does not
	// join it again until it is seen without anybody in it.
	declined int64
	// standbyFails counts the standby calls that failed in a row; standby
	// joins no voice chat again before standbyAfter.
	standbyFails int
	standbyAfter time.Time

	audioMu sync.Mutex
	onAudio func(samples []float32)
}

// New checks the settings and prepares the plugin.
func New(cfg config.PluginConfig, host plugin.Host) (*Plugin, error) {
	settings := Settings{SessionFile: "telegram.session", RingSeconds: defaultRingSeconds, IdleSeconds: defaultIdleSeconds, StandbyPollSeconds: defaultStandbyPollSeconds}
	if err := cfg.DecodeSettings(&settings); err != nil {
		return nil, err
	}
	if settings.APIID <= 0 || settings.APIHash == "" {
		return nil, errors.New("settings: api_id and api_hash are required (from https://my.telegram.org)")
	}
	if settings.SessionFile == "" {
		return nil, errors.New("settings: session_file must not be empty")
	}
	if settings.RingSeconds <= 0 || settings.RingSeconds > maxRingSeconds {
		return nil, fmt.Errorf("settings: ring_seconds must be in (0,%d]", maxRingSeconds)
	}
	if settings.IdleSeconds <= 0 || settings.IdleSeconds > maxIdleSeconds {
		return nil, fmt.Errorf("settings: idle_seconds must be in (0,%d]", maxIdleSeconds)
	}
	if settings.StandbyPollSeconds < 1 || settings.StandbyPollSeconds > maxStandbyPollSeconds {
		return nil, fmt.Errorf("settings: standby_poll_seconds must be in [1,%d]", maxStandbyPollSeconds)
	}
	p := &Plugin{
		host:         host,
		settings:     settings,
		newMedia:     func(heard sink) (media, error) { return newLink(heard) },
		lookEvery:    3 * time.Second,
		standbyEvery: time.Duration(settings.StandbyPollSeconds * float64(time.Second)),
		ringFor:      time.Duration(settings.RingSeconds * float64(time.Second)),
		idleFor:      time.Duration(settings.IdleSeconds * float64(time.Second)),
		detail:       "starting",
	}
	p.connect = func(ctx context.Context, ready func(context.Context, telegramAPI, string) error) error {
		return connectTelegram(ctx, settings, nil, ready)
	}
	return p, nil
}

// Run adds the node and keeps the plugin logged in to Telegram until ctx ends.
// Without a login it waits for one to be made with -plugin-setup, which can
// happen while gocalis runs; the node is there meanwhile and tells whoever
// calls it why it cannot.
func (p *Plugin) Run(ctx context.Context) error {
	if p.host.AddNode == nil {
		return errors.New("no way to add the node")
	}
	remove, err := p.host.AddNode(p)
	if err != nil {
		return err
	}
	defer remove()

	retry := 5 * time.Second
	for ctx.Err() == nil {
		if _, err := os.Stat(p.settings.SessionFile); err != nil {
			p.setDetail(fmt.Sprintf("not logged in: run gocalis -plugin-setup %s", p.host.ID))
			sleep(ctx, 2*time.Second)
			continue
		}
		p.setDetail("connecting to Telegram")
		// Once the account is usable the connection outlives ctx for as long as
		// a call in progress takes to leave the voice chat. Until then ctx ends
		// the attempt, which Telegram being out of reach never does.
		connCtx, stopConn := context.WithCancel(context.Background())
		var loggedIn atomic.Bool
		unwatch := context.AfterFunc(ctx, func() {
			if !loggedIn.Load() {
				stopConn()
			}
		})
		err := p.connect(connCtx, func(online context.Context, api telegramAPI, account string) error {
			loggedIn.Store(true)
			log.Printf("[Plugin %s] Logged in to Telegram as %s\n", p.host.ID, account)
			retry = 5 * time.Second
			p.setAPI(api, "logged in as "+account)
			defer p.setAPI(nil, "disconnected")
			// Standby is stopped before the call is ended, so that it
			// does not join again behind it.
			stopStandby := p.startStandby(online, api)
			select {
			case <-ctx.Done():
				stopStandby()
				p.endCall(errShutdown)
				return nil
			case <-online.Done():
				stopStandby()
				p.endCall(errOffline)
				return online.Err()
			}
		})
		unwatch()
		stopConn()
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errNotLoggedIn) {
			log.Printf("[Plugin %s] Not logged in to Telegram: run gocalis -plugin-setup %s\n", p.host.ID, p.host.ID)
			p.setDetail(fmt.Sprintf("not logged in: run gocalis -plugin-setup %s", p.host.ID))
			p.waitForLogin(ctx)
			continue
		}
		log.Printf("[Plugin %s] Telegram connection ended (%v); again in %v\n", p.host.ID, err, retry)
		p.setDetail(fmt.Sprintf("disconnected: %v", err))
		sleep(ctx, retry)
		retry = min(retry*2, time.Minute)
	}
	return nil
}

// startStandby runs standBy, when the settings ask for it, until ctx ends or
// the returned function is called, which waits for it to be over.
func (p *Plugin) startStandby(ctx context.Context, api telegramAPI) (stop func()) {
	if !p.settings.Standby {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.standBy(ctx, api)
	}()
	return func() {
		cancel()
		<-done
	}
}

// standBy joins the group's voice chat whenever somebody is in it and gocalis
// is not, until ctx ends. It looks every standbyEvery, and at once when
// Telegram reports something while gocalis is out of the voice chat (in it,
// the reports are the call's).
func (p *Plugin) standBy(ctx context.Context, api telegramAPI) {
	ticker := time.NewTicker(p.standbyEvery)
	defer ticker.Stop()
	failing := ""
	for {
		if err := p.lookIn(ctx, api); err != nil && ctx.Err() == nil {
			if err.Error() != failing {
				log.Printf("[Plugin %s] Standby: look at the voice chat: %v\n", p.host.ID, err)
			}
			failing = err.Error()
		} else {
			failing = ""
		}
		var changes <-chan struct{}
		if !p.inCall() {
			changes = api.changes()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-changes:
		}
	}
}

// inCall tells whether gocalis is in, or on its way into, the voice chat.
func (p *Plugin) inCall() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.call != nil && !p.call.over()
}

// lookIn joins the voice chat when somebody is in it and gocalis is not.
func (p *Plugin) lookIn(ctx context.Context, api telegramAPI) error {
	if p.inCall() {
		return nil
	}
	lookCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	vc, others, err := api.occupied(lookCtx, p.settings.Chat)
	cancel()
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if vc == nil || len(others) == 0 {
		p.declined = 0
		return nil
	}
	// A call still on its way out counts: how it ended may be a hangup.
	if vc.ID == p.declined || p.call != nil || p.api == nil || time.Now().Before(p.standbyAfter) {
		return nil
	}
	log.Printf("[Plugin %s] Standby: %d in the voice chat of '%s'; joining\n", p.host.ID, len(others), vc.Chat)
	c := p.newCall(nil)
	c.standby = true
	c.found = *vc
	p.call = c
	go c.run()
	return nil
}

// waitForLogin returns when the session file changes, which is what a setup
// run does.
func (p *Plugin) waitForLogin(ctx context.Context) {
	stamp := func() time.Time {
		info, err := os.Stat(p.settings.SessionFile)
		if err != nil {
			return time.Time{}
		}
		return info.ModTime()
	}
	// The failed attempt itself may still be writing the file.
	sleep(ctx, 2*time.Second)
	before := stamp()
	for ctx.Err() == nil && stamp().Equal(before) {
		sleep(ctx, 5*time.Second)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Status implements plugin.Plugin.
func (p *Plugin) Status() plugin.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	status := plugin.Status{Ready: p.api != nil, Detail: p.detail}
	if c := p.call; c != nil && !c.over() {
		if c.isAnswered() {
			status.Detail += "; in a call"
		} else {
			status.Detail += "; ringing"
		}
	}
	return status
}

// Command implements plugin.Plugin. The node is used with tts, play, ask and
// intercom; the one thing left to command is "hangup", which takes gocalis out
// of the voice chat at whatever point it is: ringing, or with somebody on the
// line.
func (p *Plugin) Command(_ context.Context, cmd plugin.Command) error {
	if cmd.Name != "hangup" {
		return fmt.Errorf("unknown command '%s' (telegram_call has: hangup)", cmd.Name)
	}
	if err := cmd.Decode(&struct{}{}); err != nil {
		return err
	}
	p.mu.Lock()
	c := p.call
	p.mu.Unlock()
	if c == nil || c.over() {
		return errors.New("no Telegram call in progress")
	}
	c.stop(errHangup)
	return nil
}

func (p *Plugin) setAPI(api telegramAPI, detail string) {
	p.mu.Lock()
	p.api, p.detail = api, detail
	p.mu.Unlock()
}

func (p *Plugin) setDetail(detail string) {
	p.mu.Lock()
	p.detail = detail
	p.mu.Unlock()
}

// Setup implements plugin.Setup: it logs the account in, asking at the
// terminal for what Telegram wants (the code it sends, the two-step password
// if the account has one), and leaves the login in the session file.
func (p *Plugin) Setup(ctx context.Context, in io.Reader, out io.Writer) error {
	if dir := filepath.Dir(p.settings.SessionFile); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create the session directory: %w", err)
		}
	}
	fmt.Fprintf(out, "Logging in to Telegram (session file: %s)\n", p.settings.SessionFile)
	ask := newPrompter(in, out)
	return connectTelegram(ctx, p.settings, ask, func(ctx context.Context, api telegramAPI, account string) error {
		fmt.Fprintf(out, "Logged in as %s.\n", account)
		telegram := api.(*client)
		if p.settings.Chat != "" {
			group, err := telegram.resolve(ctx, p.settings.Chat)
			if err == nil {
				fmt.Fprintf(out, "The chat %q is %s.\n", p.settings.Chat, group)
				return nil
			}
			fmt.Fprintf(out, "The chat %q cannot be used: %v\n", p.settings.Chat, err)
		}
		groups, err := telegram.groups(ctx)
		if err != nil {
			return fmt.Errorf("list the account's groups: %w", err)
		}
		if len(groups) == 0 {
			fmt.Fprintln(out, "The account is in no group yet.", errNotAGroup)
			return nil
		}
		fmt.Fprintln(out, "Groups the account is in (\"chat\" takes a title or an id):")
		for _, group := range groups {
			fmt.Fprintf(out, "  %s\n", group)
		}
		return nil
	})
}

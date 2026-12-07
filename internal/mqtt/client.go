// Package mqtt provides a lightweight MQTT transport adapter for the central brain.
package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"gocalis/internal/protocol"
	"gocalis/internal/taskgroup"

	paho "github.com/eclipse/paho.mqtt.golang"
)

const (
	defaultTopicPrefix = "gocalis"
	defaultQoS         = 1
)

// Config holds MQTT connection and topic settings.
type Config struct {
	Broker        string
	ClientID      string
	Username      string
	Password      string
	TopicPrefix   string
	QoS           byte
	AutoReconnect bool
}

// Client wraps a Paho MQTT connection and routes commands through the shared Executor.
//
// Besides the events it keeps two retained topics for clients that come and go
// (an app): <prefix>/status, "online" or "offline" (the broker publishes
// "offline" when gocalis goes away without saying so), and
// <prefix>/state/intercom, the calls in progress ({"calls": [...]}), republished
// whenever an intercom event changes them, and <prefix>/state/wake, whether
// each node's wake word is on ({"living_room": true}), on connect, as each node
// comes up and on every "wake" command; emptied when gocalis closes.
type Client struct {
	tasks     *taskgroup.Group
	closeOnce sync.Once
	cfg       Config
	client    paho.Client
	executor  *protocol.Executor

	// stateDirty asks the state loop to republish the intercom state.
	stateDirty chan struct{}
}

// noCalls is the intercom state when there is no call.
var noCalls = []byte(`{"calls":[]}`)

// NewClient creates an MQTT client bound to the given executor.
func NewClient(ctx context.Context, cfg Config, executor *protocol.Executor) (*Client, error) {
	if cfg.TopicPrefix == "" {
		cfg.TopicPrefix = defaultTopicPrefix
	}
	if cfg.QoS > 2 {
		cfg.QoS = defaultQoS
	}
	if cfg.ClientID == "" {
		cfg.ClientID = fmt.Sprintf("gocalis-%d", time.Now().Unix())
	}

	c := &Client{cfg: cfg, executor: executor, tasks: taskgroup.New(ctx, 64), stateDirty: make(chan struct{}, 1)}
	if err := c.tasks.Go(c.publishStates); err != nil {
		return nil, err
	}
	opts := paho.NewClientOptions().
		AddBroker(cfg.Broker).
		SetClientID(cfg.ClientID).
		SetWill(c.statusTopic(), "offline", c.cfg.QoS, true).
		SetAutoReconnect(cfg.AutoReconnect).
		SetConnectRetry(false).
		SetConnectTimeout(10 * time.Second).
		SetConnectRetryInterval(5 * time.Second).
		SetOnConnectHandler(func(client paho.Client) {
			client.Publish(c.statusTopic(), c.cfg.QoS, true, "online")
			c.markState()
			_ = c.tasks.Go(func(ctx context.Context) {
				topics := map[string]byte{}
				for _, action := range []string{"tts", "asr", "speaker_id", "ask", "play", "intercom", "intercom_leave", "intercom_stop", "plugin", "wake", "sound"} {
					topics[c.cmdTopic(action)] = c.cfg.QoS
				}
				token := client.SubscribeMultiple(topics, c.onMessage)
				select {
				case <-ctx.Done():
					return
				case <-token.Done():
				}
				if err := token.Error(); err != nil {
					log.Printf("[MQTT] subscribe failed: %v", err)
				}
			})
		}).
		SetConnectionLostHandler(func(_ paho.Client, err error) {
			log.Printf("[MQTT] Connection lost: %v\n", err)
		})

	if cfg.Username != "" {
		opts.SetUsername(cfg.Username)
		opts.SetPassword(cfg.Password)
	}

	c.client = paho.NewClient(opts)
	return c, nil
}

// Connect establishes the MQTT connection and subscribes to command topics.
func (c *Client) Connect(ctx context.Context) error {
	token := c.client.Connect()
	select {
	case <-ctx.Done():
		c.Close()
		return ctx.Err()
	case <-token.Done():
		return token.Error()
	}
}

// Publish sends an event to the MQTT broker.
func (c *Client) Publish(event protocol.Response) {
	if !c.client.IsConnected() {
		return
	}

	payload, err := json.Marshal(event)
	if err != nil {
		log.Printf("[MQTT] Failed to marshal event: %v\n", err)
		return
	}

	if strings.HasPrefix(event.Event, "intercom_") || event.Event == "wake_state" {
		c.markState()
	}
	topic := c.eventTopic(event.Event)
	if err := c.tasks.Go(func(parent context.Context) {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		token := c.client.Publish(topic, c.cfg.QoS, false, payload)
		select {
		case <-ctx.Done():
			return
		case <-token.Done():
		}
		if err := token.Error(); err != nil {
			log.Printf("[MQTT] publish %s: %v", topic, err)
		}
	}); err != nil {
		log.Printf("[MQTT] publish skipped: %v", err)
	}
}

// Close disconnects from the broker, saying that gocalis is offline, that it
// has no call any more and no node whose wake word it switches.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.tasks.Close()
		if c.client.IsConnected() {
			c.client.Publish(c.stateTopic("intercom"), c.cfg.QoS, true, noCalls).WaitTimeout(time.Second)
			c.client.Publish(c.stateTopic("wake"), c.cfg.QoS, true, "{}").WaitTimeout(time.Second)
			c.client.Publish(c.statusTopic(), c.cfg.QoS, true, "offline").WaitTimeout(time.Second)
		}
		c.client.Disconnect(250)
	})
}

// markState asks for the intercom state to be republished.
func (c *Client) markState() {
	select {
	case c.stateDirty <- struct{}{}:
	default:
	}
}

// publishStates republishes the intercom state, retained, each time it is
// asked to. A single loop does it, reading the state when it publishes, so the
// last state published is always the latest one.
func (c *Client) publishStates(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stateDirty:
		}
		if !c.client.IsConnected() {
			continue // the connect handler asks again
		}
		payload := noCalls
		if c.executor != nil && c.executor.IntercomEngine != nil {
			data, err := json.Marshal(map[string]any{"calls": c.executor.IntercomEngine.Calls()})
			if err != nil {
				log.Printf("[MQTT] intercom state: %v", err)
				continue
			}
			payload = data
		}
		token := c.client.Publish(c.stateTopic("intercom"), c.cfg.QoS, true, payload)
		select {
		case <-ctx.Done():
			return
		case <-token.Done():
		}
		if err := token.Error(); err != nil {
			log.Printf("[MQTT] publish intercom state: %v", err)
		}
		if c.executor != nil && c.executor.Brain != nil {
			wake := map[string]bool{}
			for _, n := range c.executor.Brain.ListNodes() {
				if n.Wake != nil {
					wake[n.NodeID] = *n.Wake
				}
			}
			data, _ := json.Marshal(wake)
			token := c.client.Publish(c.stateTopic("wake"), c.cfg.QoS, true, data)
			select {
			case <-ctx.Done():
				return
			case <-token.Done():
			}
			if err := token.Error(); err != nil {
				log.Printf("[MQTT] publish wake state: %v", err)
			}
		}
	}
}

func (c *Client) onMessage(_ paho.Client, msg paho.Message) {
	if len(msg.Payload()) > 8<<20 {
		log.Printf("[MQTT] oversized command rejected")
		return
	}
	var req protocol.Request
	if err := json.Unmarshal(msg.Payload(), &req); err != nil {
		log.Printf("[MQTT] Invalid JSON payload on %s: %v\n", msg.Topic(), err)
		c.executor.Publisher.Publish(protocol.Response{
			Event:   "error",
			Status:  "error",
			Message: "invalid JSON payload",
		})
		return
	}

	// Infer action from topic if not present in payload.
	if req.Action == "" {
		req.Action = actionFromTopic(msg.Topic(), c.cfg.TopicPrefix)
	}

	if err := c.executor.Submit(req); err != nil {
		c.executor.Publisher.Publish(protocol.Response{Event: "error", NodeID: req.NodeID, Status: "error", Message: err.Error()})
	}
}

func (c *Client) cmdTopic(action string) string {
	return fmt.Sprintf("%s/cmd/%s", c.cfg.TopicPrefix, action)
}

func (c *Client) eventTopic(event string) string {
	return fmt.Sprintf("%s/event/%s", c.cfg.TopicPrefix, event)
}

func (c *Client) stateTopic(name string) string {
	return fmt.Sprintf("%s/state/%s", c.cfg.TopicPrefix, name)
}

func (c *Client) statusTopic() string {
	return c.cfg.TopicPrefix + "/status"
}

func actionFromTopic(topic string, prefix string) string {
	expected := fmt.Sprintf("%s/cmd/", prefix)
	if len(topic) > len(expected) && topic[:len(expected)] == expected {
		return topic[len(expected):]
	}
	return ""
}

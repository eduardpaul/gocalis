// Package mqtt provides a lightweight MQTT transport adapter for the central brain.
package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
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
// Besides the events it keeps retained topics for clients that come and go
// (an app, an automation that starts after gocalis): <prefix>/status, "online"
// or "offline" (the broker publishes "offline" when gocalis goes away without
// saying so), and one <prefix>/state/<key> per retained state of the executor
// (protocol.Executor.State): state/intercom, the calls in progress
// ({"calls": [...]}), and state/node/<id>, each node ({"node_id", "ready",
// "settings"}). A state is published on connect and whenever an event says it
// changed (protocol.Response.StateKey), and left as the executor's offline
// value when gocalis closes: no calls, and no retained message for a node.
type Client struct {
	tasks     *taskgroup.Group
	closeOnce sync.Once
	cfg       Config
	client    paho.Client
	executor  *protocol.Executor

	// The states to publish again, and the state loop's cue to do it.
	dirtyMu    sync.Mutex
	dirty      map[string]bool
	stateDirty chan struct{}
}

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

	c := &Client{cfg: cfg, executor: executor, tasks: taskgroup.New(ctx, 64), dirty: map[string]bool{}, stateDirty: make(chan struct{}, 1)}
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
			c.markState(c.executor.StateKeys()...)
			_ = c.tasks.Go(func(ctx context.Context) {
				topics := map[string]byte{}
				for _, action := range protocol.Actions() {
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

	if event.StateKey != "" {
		c.markState(event.StateKey)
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

// Close disconnects from the broker, saying that gocalis is offline and
// leaving each retained state as it is with gocalis gone.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.tasks.Close()
		if c.client.IsConnected() {
			for _, key := range c.executor.StateKeys() {
				c.client.Publish(c.stateTopic(key), c.cfg.QoS, true, statePayload(c.executor.OfflineState(key))).WaitTimeout(time.Second)
			}
			c.client.Publish(c.statusTopic(), c.cfg.QoS, true, "offline").WaitTimeout(time.Second)
		}
		c.client.Disconnect(250)
	})
}

// markState asks for these retained states to be published again.
func (c *Client) markState(keys ...string) {
	c.dirtyMu.Lock()
	for _, key := range keys {
		c.dirty[key] = true
	}
	c.dirtyMu.Unlock()
	select {
	case c.stateDirty <- struct{}{}:
	default:
	}
}

// publishStates republishes the retained states it is asked to. A single loop
// does it, reading each state when it publishes, so the last value published
// is always the latest one.
func (c *Client) publishStates(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stateDirty:
		}
		if !c.client.IsConnected() {
			continue // the connect handler asks again, for every state
		}
		for _, key := range c.takeDirty() {
			value, ok := c.executor.State(key)
			if !ok {
				continue
			}
			token := c.client.Publish(c.stateTopic(key), c.cfg.QoS, true, statePayload(value))
			select {
			case <-ctx.Done():
				return
			case <-token.Done():
			}
			if err := token.Error(); err != nil {
				log.Printf("[MQTT] publish state %s: %v", key, err)
			}
		}
	}
}

// takeDirty returns the states asked for since the last call, sorted, and
// forgets them.
func (c *Client) takeDirty() []string {
	c.dirtyMu.Lock()
	defer c.dirtyMu.Unlock()
	keys := make([]string, 0, len(c.dirty))
	for key := range c.dirty {
		keys = append(keys, key)
	}
	clear(c.dirty)
	sort.Strings(keys)
	return keys
}

// statePayload is a state's value as a retained message: its JSON, or nothing
// at all for nil, which takes the retained message away.
func statePayload(value any) []byte {
	if value == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		log.Printf("[MQTT] state: %v", err)
		return nil
	}
	return data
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
		c.executor.Publisher.Publish(protocol.Response{Event: "error", NodeID: req.NodeID, RequestID: req.RequestID, Status: "error", Message: err.Error()})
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

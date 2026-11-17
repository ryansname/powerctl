package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// TopicRoute binds a set of subscribed topics to a destination channel.
// mqttWorker subscribes to every topic in Topics and forwards each incoming
// message on that topic to Channel.
type TopicRoute struct {
	Topics  []string
	Channel chan<- SensorMessage
}

// unavailablePassthroughTopics are delivered even when HA reports them
// unavailable, for workers that act on the dropout itself rather than treating
// it as a missing reading.
var unavailablePassthroughTopics = map[string]bool{
	TopicTilesState: true, // acTileWorker re-applies the colour once the tiles return
}

// Inverters 1-9 (not the Multiplus). A dropped-out inverter is treated as off and
// producing nothing: holding its last reading counts phantom generation, and its
// retained unavailable would otherwise hold the startup gate shut.
const inverterSwitchOff = "off"

var (
	inverterPowerTopicRe  = regexp.MustCompile(`^homeassistant/sensor/powerhouse_inverter_[1-9]_switch_0_power/state$`)
	inverterSwitchTopicRe = regexp.MustCompile(`^homeassistant/switch/powerhouse_inverter_[1-9]_switch_0/state$`)
)

// inverterDropoutValue replaces an unavailable inverter reading with its off value.
func inverterDropoutValue(topic, value string) string {
	switch {
	case value != "unavailable":
		return value
	case inverterPowerTopicRe.MatchString(topic):
		return "0"
	case inverterSwitchTopicRe.MatchString(topic):
		return inverterSwitchOff
	}
	return value
}

// isDroppedValue reports whether an incoming payload is an HA dropout marker
// rather than a reading. An empty payload is a retained-message delete.
func isDroppedValue(topic, value string) bool {
	switch value {
	case "unavailable":
		return !unavailablePassthroughTopics[topic]
	case "", "Undefined", "unknown":
		return true
	}
	return false
}

// availabilityFlagTopics map a subscribed topic to an internal on/off flag tracking
// whether its latest payload is a reading or an HA dropout. The reading itself
// still holds its last value (see isDroppedValue), which suits workers that keep
// acting on it; the flag is for those that must stop when the source has died.
var availabilityFlagTopics = map[string]string{
	PowerwallSOCTopic: TopicPowerwallSOCAvailable,
}

const (
	availabilityFlagOn  = "on"
	availabilityFlagOff = "off"
)

// incomingMessages turns one received payload into the SensorMessages to forward:
// the reading unless it is a dropout, plus the topic's availability flag if it has one.
func incomingMessages(topic, payload string) []SensorMessage {
	value := inverterDropoutValue(topic, payload)
	// TODO: Track how long sensors have been invalid and send notification
	dropped := isDroppedValue(topic, value)

	var msgs []SensorMessage
	if flagTopic, ok := availabilityFlagTopics[topic]; ok {
		flag := availabilityFlagOn
		if dropped {
			flag = availabilityFlagOff
		}
		msgs = append(msgs, SensorMessage{Topic: flagTopic, Value: flag})
	}
	if !dropped {
		msgs = append(msgs, SensorMessage{Topic: topic, Value: value})
	}
	return msgs
}

// mqttWorker manages MQTT connection and forwards messages to routed channels.
func mqttWorker(
	ctx context.Context,
	broker string,
	port int,
	routes []TopicRoute,
	username, password, clientID string,
	clientChan chan<- mqtt.Client,
	onConnect func(),
) {
	// Connect to MQTT broker
	opts := mqtt.NewClientOptions()
	opts.AddBroker(fmt.Sprintf("tcp://%s:%d", broker, port))
	opts.SetClientID(clientID)
	opts.SetUsername(username)
	opts.SetPassword(password)
	opts.SetAutoReconnect(true)
	opts.SetConnectRetryInterval(5 * time.Second)

	// Set up connection lost handler
	opts.SetConnectionLostHandler(func(client mqtt.Client, err error) {
		log.Printf("MQTT connection lost: %v\n", err)
	})

	// Set up connection handler
	opts.SetOnConnectHandler(func(client mqtt.Client) {
		log.Printf("Connected to MQTT broker at %s\n", broker) //nolint:gosec // broker host from operator-set env config, not untrusted input

		// Send the new client to the sender worker
		select {
		case clientChan <- client:
			log.Println("Sent new MQTT client to sender worker")
		case <-ctx.Done():
			return
		}

		// Subscribe to all routed topics
		for _, route := range routes {
			ch := route.Channel
			for _, topic := range route.Topics {
				token := client.Subscribe(topic, 0, func(client mqtt.Client, msg mqtt.Message) {
					for _, sensorMsg := range incomingMessages(msg.Topic(), string(msg.Payload())) {
						select {
						case ch <- sensorMsg:
						case <-ctx.Done():
							return
						}
					}
				})

				if token.Wait() && token.Error() != nil {
					log.Printf("Failed to subscribe to topic %s: %v\n", topic, token.Error())
				} else {
					log.Printf("Subscribed to topic: %s\n", topic)
				}
			}
		}

		// Subscriptions are live: run the on-connect hook (re-announce discovery,
		// restore durable state). Run in a goroutine so its publishes can't block
		// the paho callback. The state restore loops back through our own
		// subscriptions above.
		if onConnect != nil {
			go onConnect()
		}
	})

	client := mqtt.NewClient(opts)

	// Connect to broker
	log.Printf("Connecting to MQTT broker at %s...\n", broker) //nolint:gosec // broker host from operator-set env config, not untrusted input
	if token := client.Connect(); token.Wait() && token.Error() != nil {
		log.Printf("Failed to connect to MQTT broker: %v\n", token.Error())
		return
	}

	// Keep worker alive until context is done
	<-ctx.Done()

	// Cleanup
	if client.IsConnected() {
		client.Disconnect(250)
		log.Println("Disconnected from MQTT broker")
	}
}

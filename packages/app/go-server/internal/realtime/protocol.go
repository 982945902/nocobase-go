package realtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
)

const MaxMessageBytes = 64 * 1024

const (
	TypeSubscribe    = "subscribe"
	TypeUnsubscribe  = "unsubscribe"
	TypePublish      = "publish"
	TypePing         = "ping"
	TypeResync       = "resync"
	TypeSubscribed   = "subscribed"
	TypeUnsubscribed = "unsubscribed"
	TypeEvent        = "event"
	TypeError        = "error"
	TypePong         = "pong"
)

type ProtocolError struct {
	Code    string
	Message string
}

func (e *ProtocolError) Error() string { return e.Message }

func failure(code, message string) *ProtocolError {
	return &ProtocolError{Code: code, Message: message}
}

func messageTooLarge() *ProtocolError {
	return failure("MESSAGE_TOO_LARGE", "Realtime message is too large.")
}

func cancelled() *ProtocolError {
	return failure("SUBSCRIPTION_CANCELLED", "Realtime subscription was cancelled.")
}

// A nil Payload means that the property was absent. The bytes "null" represent an explicit null.
type ClientMessage struct {
	Type           string          `json:"type"`
	ID             string          `json:"id,omitempty"`
	Topic          string          `json:"topic,omitempty"`
	SubscriptionID string          `json:"subscriptionId,omitempty"`
	Payload        json.RawMessage `json:"payload,omitempty"`
}

type ServerMessage struct {
	Type           string          `json:"type"`
	ID             string          `json:"id,omitempty"`
	Topic          string          `json:"topic,omitempty"`
	SubscriptionID string          `json:"subscriptionId,omitempty"`
	EventID        string          `json:"eventId,omitempty"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	PublishedAt    string          `json:"publishedAt,omitempty"`
	Code           string          `json:"code,omitempty"`
	Message        string          `json:"message,omitempty"`
}

var topicPattern = regexp.MustCompile(`^[a-z][a-z0-9:-]{0,127}$`)

func ValidateTopic(topic string) error {
	if !topicPattern.MatchString(topic) {
		return failure("INVALID_TOPIC", "Realtime topic is invalid.")
	}
	return nil
}

func ParseClientMessage(data []byte) (ClientMessage, error) {
	wire, kind, err := parseWire(data)
	if err != nil {
		return ClientMessage{}, err
	}
	message := ClientMessage{Type: kind, ID: wire.optionalString("id")}
	switch kind {
	case TypeSubscribe, TypePublish:
		message.Topic, err = wire.topic()
		if kind == TypePublish {
			message.Payload = wire["payload"]
		}
	case TypeUnsubscribe:
		message.SubscriptionID, message.Topic, err = wire.selector("Unsubscribe requires a subscriptionId or topic.")
	case TypePing:
	default:
		err = unknownMessageType(kind)
	}
	if err != nil {
		return ClientMessage{}, err
	}
	return message, nil
}

func ParseServerMessage(data []byte) (ServerMessage, error) {
	wire, kind, err := parseWire(data)
	if err != nil {
		return ServerMessage{}, err
	}
	message := ServerMessage{Type: kind}
	switch kind {
	case TypeResync:
	case TypeSubscribed:
		message.ID = wire.optionalString("id")
		message.Topic, err = wire.topic()
		if err == nil {
			message.SubscriptionID, err = wire.requiredString("subscriptionId", "Realtime subscription id is required.")
		}
	case TypeUnsubscribed:
		message.ID = wire.optionalString("id")
		message.SubscriptionID, message.Topic, err = wire.selector("Unsubscribed message requires a subscriptionId or topic.")
	case TypeEvent:
		message.Topic, err = wire.topic()
		message.EventID = wire.optionalString("eventId")
		message.Payload = wire["payload"]
		if err == nil {
			message.PublishedAt, err = wire.requiredString("publishedAt", "Realtime event publishedAt is required.")
		}
	case TypeError:
		message.ID = wire.optionalString("id")
		message.Code, err = wire.requiredString("code", "Realtime error code is required.")
		if err == nil {
			message.Message, err = wire.requiredString("message", "Realtime error message is required.")
		}
	case TypePong:
		message.ID = wire.optionalString("id")
	default:
		err = unknownMessageType(kind)
	}
	if err != nil {
		return ServerMessage{}, err
	}
	return message, nil
}

func EncodeClientMessage(message ClientMessage) ([]byte, error) { return encodeJSON(message) }
func EncodeServerMessage(message ServerMessage) ([]byte, error) { return encodeJSON(message) }

func encodeJSON(value any) ([]byte, error) {
	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return output.Bytes()[:output.Len()-1], nil
}

type wireMessage map[string]json.RawMessage

func parseWire(data []byte) (wireMessage, string, error) {
	if len(data) > MaxMessageBytes {
		return nil, "", messageTooLarge()
	}
	var value wireMessage
	if err := json.Unmarshal(data, &value); err != nil && !json.Valid(data) {
		return nil, "", failure("INVALID_JSON", "Realtime message must be valid JSON.")
	}
	var kind string
	if raw := value["type"]; len(raw) != 0 && raw[0] == '"' && json.Unmarshal(raw, &kind) == nil {
		return value, kind, nil
	}
	return nil, "", failure("INVALID_MESSAGE", "Realtime message type is required.")
}

func (value wireMessage) optionalString(key string) string {
	var result string
	_ = json.Unmarshal(value[key], &result)
	return result
}

func (value wireMessage) requiredString(key, message string) (string, error) {
	result := value.optionalString(key)
	if result == "" {
		return "", failure("INVALID_MESSAGE", message)
	}
	return result, nil
}

func (value wireMessage) topic() (string, error) {
	raw := value["topic"]
	if len(raw) == 0 || raw[0] != '"' {
		return "", failure("INVALID_TOPIC", "Realtime topic is required.")
	}
	topic := value.optionalString("topic")
	return topic, ValidateTopic(topic)
}

func (value wireMessage) selector(message string) (id, topic string, err error) {
	if _, present := value["topic"]; present {
		topic, err = value.topic()
		if err != nil {
			return "", "", err
		}
	}
	id = value.optionalString("subscriptionId")
	if id == "" && topic == "" {
		return "", "", failure("INVALID_UNSUBSCRIBE", message)
	}
	return id, topic, nil
}

func unknownMessageType(kind string) error {
	return failure("UNKNOWN_MESSAGE_TYPE", fmt.Sprintf("Unknown realtime message type \"%s\".", kind))
}

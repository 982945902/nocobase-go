package realtime

import (
	"context"
	"regexp"
	"strings"
)

type Audience string

const (
	AudiencePublic Audience = "public"
	AudienceUser   Audience = "user"
)

type Delivery string

const (
	DeliveryAll    Delivery = "all"
	DeliveryLatest Delivery = "latest"
)

type TopicOptions struct {
	Audience      Audience
	Authenticated bool
	Delivery      Delivery
	Authorize     func(context.Context, AuthorizationContext) (bool, error)
	ParsePayload  func(any) (any, error)
}

type topicDefinition struct {
	pattern    string
	segments   []string
	parameters map[int]string
	options    TopicOptions
}

type Topic struct {
	service    *Service
	definition *topicDefinition
}

type TopicFamily struct {
	service    *Service
	definition *topicDefinition
}

var parameterPattern = regexp.MustCompile(`^\{([a-zA-Z][a-zA-Z0-9]*)\}$`)
var parameterValuePattern = regexp.MustCompile(`^[a-z0-9-]+$`)

func compileTopic(pattern string, options TopicOptions, family bool) (*topicDefinition, error) {
	if options.Audience == "" {
		options.Audience = AudiencePublic
	}
	if (options.Audience != AudiencePublic && options.Audience != AudienceUser) || (family && options.Audience != AudiencePublic) {
		return nil, failure("INVALID_AUDIENCE", "Realtime topic audience is invalid.")
	}
	if options.Delivery != "" && options.Delivery != DeliveryAll && options.Delivery != DeliveryLatest {
		return nil, failure("INVALID_DELIVERY", "Realtime delivery policy is invalid.")
	}
	definition := &topicDefinition{pattern: pattern, options: options}
	if !family {
		if err := ValidateTopic(pattern); err != nil {
			return nil, err
		}
		definition.segments = strings.Split(pattern, ":")
		return definition, nil
	}
	definition.segments = strings.Split(pattern, ":")
	definition.parameters = make(map[int]string)
	names := make(map[string]struct{})
	for index, segment := range definition.segments {
		match := parameterPattern.FindStringSubmatch(segment)
		if match == nil {
			continue
		}
		name := match[1]
		_, duplicate := names[name]
		if index == 0 || duplicate {
			return nil, failure("INVALID_TOPIC", "Topic parameters must be unique and follow a namespace.")
		}
		names[name] = struct{}{}
		definition.parameters[index] = name
		definition.segments[index] = "value"
	}
	if err := ValidateTopic(strings.Join(definition.segments, ":")); err != nil {
		return nil, err
	}
	if len(definition.parameters) == 0 {
		return nil, failure("INVALID_TOPIC", "A topic family requires a parameter.")
	}
	return definition, nil
}

func (d *topicDefinition) overlaps(other *topicDefinition) bool {
	if len(d.segments) != len(other.segments) {
		return false
	}
	for index, segment := range d.segments {
		if d.parameters[index] == "" && other.parameters[index] == "" && segment != other.segments[index] {
			return false
		}
	}
	return true
}

func (d *topicDefinition) matches(topic string) bool {
	if len(d.parameters) == 0 {
		return d.pattern == topic
	}
	for index, expected := range d.segments {
		segment, remaining, hasMore := strings.Cut(topic, ":")
		if hasMore != (index < len(d.segments)-1) {
			return false
		}
		if d.parameters[index] != "" {
			if segment == "" {
				return false
			}
		} else if segment != expected {
			return false
		}
		topic = remaining
	}
	return true
}

func (d *topicDefinition) params(topic string) map[string]string {
	params := make(map[string]string, len(d.parameters))
	if len(d.parameters) != 0 {
		for index, segment := range strings.Split(topic, ":") {
			if name := d.parameters[index]; name != "" {
				params[name] = segment
			}
		}
	}
	return params
}

func (s *Service) RegisterTopic(topic string, options TopicOptions) (func(), error) {
	handle, err := s.DefineTopic(topic, options)
	if err != nil {
		return nil, err
	}
	return handle.Close, nil
}

func (s *Service) DefineTopic(topic string, options TopicOptions) (*Topic, error) {
	definition, err := s.registerTopic(topic, options, false)
	if err != nil {
		return nil, err
	}
	return &Topic{service: s, definition: definition}, nil
}

func (s *Service) DefineTopicFamily(pattern string, options TopicOptions) (*TopicFamily, error) {
	definition, err := s.registerTopic(pattern, options, true)
	if err != nil {
		return nil, err
	}
	return &TopicFamily{service: s, definition: definition}, nil
}

func (s *Service) registerTopic(pattern string, options TopicOptions, family bool) (*topicDefinition, error) {
	definition, err := compileTopic(pattern, options, family)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, serviceClosed()
	}
	for _, existing := range s.definitions {
		if existing.overlaps(definition) {
			return nil, failure("TOPIC_ALREADY_REGISTERED", "Realtime topic definitions overlap.")
		}
	}
	s.definitions[definition.pattern] = definition
	return definition, nil
}

func (s *Service) findTopicLocked(topic string) *topicDefinition {
	if definition := s.definitions[topic]; definition != nil {
		return definition
	}
	for _, definition := range s.definitions {
		if len(definition.parameters) != 0 && definition.matches(topic) {
			return definition
		}
	}
	return nil
}

func (t *Topic) Name() string       { return t.definition.pattern }
func (t *Topic) Audience() Audience { return t.definition.options.Audience }
func (t *Topic) Close()             { t.service.unregister(t.definition) }
func (t *Topic) Publish(ctx context.Context, payload any) (PublishResult, error) {
	return t.service.publish(ctx, t.definition, t.Name(), payload, PublishOptions{})
}
func (t *Topic) PublishFor(ctx context.Context, userID string, payload any) (PublishResult, error) {
	return t.service.publish(ctx, t.definition, t.Name(), payload, PublishOptions{UserID: userID})
}

func (t *TopicFamily) Pattern() string { return t.definition.pattern }
func (t *TopicFamily) Close()          { t.service.unregister(t.definition) }

func (t *TopicFamily) Matches(topic string) bool {
	return ValidateTopic(topic) == nil && t.definition.matches(topic)
}

func (t *TopicFamily) Topic(params map[string]string) (string, error) {
	var topic strings.Builder
	for index, segment := range t.definition.segments {
		if index > 0 {
			topic.WriteByte(':')
		}
		if parameter := t.definition.parameters[index]; parameter != "" {
			segment = params[parameter]
			if !parameterValuePattern.MatchString(segment) {
				return "", failure("INVALID_TOPIC", "Invalid topic parameter \""+parameter+"\".")
			}
		}
		topic.WriteString(segment)
	}
	value := topic.String()
	return value, ValidateTopic(value)
}

func (t *TopicFamily) Publish(ctx context.Context, params map[string]string, payload any) (PublishResult, error) {
	topic, err := t.Topic(params)
	if err != nil {
		return PublishResult{}, err
	}
	return t.service.publish(ctx, t.definition, topic, payload, PublishOptions{})
}

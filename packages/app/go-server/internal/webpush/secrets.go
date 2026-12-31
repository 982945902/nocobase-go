package webpush

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
)

const subscriptionPurpose = "web-push/subscription"

var base64URL = base64.RawURLEncoding

func jsonBytes(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	data := out.Bytes()
	return data[:len(data)-1], nil
}

func (s *Service) sealSubscription(id, userID string, value subscription) (string, error) {
	plaintext, err := jsonBytes(value)
	if err != nil {
		return "", err
	}
	return s.keys.Seal(string(plaintext), id, userID)
}

func (s *Service) openSubscription(row subscriptionRow) (subscription, error) {
	var result subscription
	plaintext, err := s.keys.Open(row.sealed, row.ID, row.userID)
	if err != nil || json.Unmarshal([]byte(plaintext), &result) != nil {
		return result, errors.New("invalid sealed Web Push subscription")
	}
	return result, nil
}

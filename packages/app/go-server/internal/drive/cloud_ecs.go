package drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"golang.org/x/sync/singleflight"
)

const (
	ecsMetadataOrigin = "http://100.100.100.200"
	ecsRolesPath      = "/latest/meta-data/ram/security-credentials/"
)

type ecsCredentials struct {
	origin, role string
	client       *http.Client
	flight       singleflight.Group
	mu           sync.RWMutex
	value        credentials.Credentials
	// Token state is accessed only by the singleflight callback.
	token        string
	tokenExpires time.Time
}

func newECSCredentials(origin, role string) *ecsCredentials {
	transport := &http.Transport{}
	return &ecsCredentials{origin: origin, role: role, client: &http.Client{Transport: transport, Timeout: time.Second, CheckRedirect: rejectCloudRedirect}}
}

func (p *ecsCredentials) fresh() (credentials.Credentials, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.value, p.value.Expires != nil && time.Until(*p.value.Expires) > 5*time.Minute
}

func (p *ecsCredentials) GetCredentials(ctx context.Context) (credentials.Credentials, error) {
	if value, ok := p.fresh(); ok {
		return value, nil
	}
	result := p.flight.DoChan("credentials", func() (any, error) {
		if value, ok := p.fresh(); ok {
			return value, nil
		}
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		value, err := p.refresh(bounded)
		if err == nil {
			p.mu.Lock()
			p.value = value
			p.mu.Unlock()
		}
		return value, err
	})
	select {
	case <-ctx.Done():
		return credentials.Credentials{}, ctx.Err()
	case item := <-result:
		return item.Val.(credentials.Credentials), item.Err
	}
}

type ecsMetadataError struct {
	status    int
	retryable bool
}

func (e ecsMetadataError) Error() string {
	if e.status == 0 {
		return "Aliyun ECS metadata request failed"
	}
	return fmt.Sprintf("Aliyun ECS metadata returned HTTP %d", e.status)
}

func (p *ecsCredentials) refresh(ctx context.Context) (credentials.Credentials, error) {
	renewed := false
	for attempt := 0; ; attempt++ {
		value, err := p.fetch(ctx)
		if err == nil {
			return value, nil
		}
		var requestError ecsMetadataError
		if attempt == 2 || !errors.As(err, &requestError) {
			return value, err
		}
		if requestError.status == http.StatusUnauthorized {
			p.token = ""
			if renewed {
				return value, err
			}
			renewed = true
		} else if !requestError.retryable {
			return value, err
		}
		delay := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			delay.Stop()
			return value, ctx.Err()
		case <-delay.C:
		}
	}
}

func (p *ecsCredentials) fetch(ctx context.Context) (credentials.Credentials, error) {
	if p.token == "" || !time.Now().Before(p.tokenExpires) {
		started := time.Now()
		token, err := p.request(ctx, http.MethodPut, "/latest/api/token")
		if err != nil {
			return credentials.Credentials{}, err
		}
		nextToken := strings.TrimSpace(string(token))
		if nextToken == "" || strings.ContainsAny(nextToken, "\r\n") {
			return credentials.Credentials{}, errors.New("Aliyun ECS metadata returned an invalid token")
		}
		p.token, p.tokenExpires = nextToken, started.Add(359*time.Minute)
	}
	role := p.role
	if role == "" {
		response, err := p.request(ctx, http.MethodGet, ecsRolesPath)
		if err != nil {
			return credentials.Credentials{}, err
		}
		roles := strings.Fields(string(response))
		if len(roles) != 1 {
			return credentials.Credentials{}, errors.New("Aliyun ECS metadata did not return a single role")
		}
		role = roles[0]
	}
	if role == "." || role == ".." || strings.ContainsAny(role, "/\\") {
		return credentials.Credentials{}, errors.New("Aliyun ECS metadata role name is invalid")
	}
	response, err := p.request(ctx, http.MethodGet, ecsRolesPath+url.PathEscape(role))
	if err != nil {
		return credentials.Credentials{}, err
	}
	var value struct {
		Code, AccessKeyId, AccessKeySecret, SecurityToken string
		Expiration                                        time.Time
	}
	if json.Unmarshal(response, &value) != nil || value.Code != "Success" || !time.Now().Before(value.Expiration) ||
		strings.TrimSpace(value.AccessKeyId) == "" || strings.TrimSpace(value.AccessKeySecret) == "" || strings.TrimSpace(value.SecurityToken) == "" {
		return credentials.Credentials{}, errors.New("Aliyun ECS metadata returned invalid role credentials")
	}
	return credentials.Credentials{AccessKeyID: value.AccessKeyId, AccessKeySecret: value.AccessKeySecret, SecurityToken: value.SecurityToken, Expires: &value.Expiration}, nil
}

func (p *ecsCredentials) request(ctx context.Context, method, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.origin+path, nil)
	if err != nil {
		return nil, ecsMetadataError{}
	}
	if method == http.MethodPut {
		req.Header.Set("X-aliyun-ecs-metadata-token-ttl-seconds", "21600")
	} else {
		req.Header.Set("X-aliyun-ecs-metadata-token", p.token)
	}
	response, err := p.client.Do(req)
	if err != nil {
		return nil, ecsMetadataError{retryable: true}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, ecsMetadataError{status: response.StatusCode, retryable: response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500}
	}
	const maxMetadata = 64 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMetadata+1))
	if err != nil {
		return nil, ecsMetadataError{retryable: true}
	}
	if len(body) > maxMetadata {
		return nil, errors.New("Aliyun ECS metadata response exceeded its size limit")
	}
	return body, nil
}

package drive

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

type ossBackend struct {
	bucket, visibility string
	acl                bool
	endpoint           url.URL
	provider           credentials.CredentialsProvider
	client             *oss.Client
}

func newOSSBackend(entry map[string]any, bucket, region, visibility string, transport http.RoundTripper) *ossBackend {
	var provider credentials.CredentialsProvider
	if cloudCredential(entry, "provider") == "aliyun-ecs-ram-role" {
		provider = newECSCredentials(ecsMetadataOrigin, nonEmpty(cloudCredential(entry, "roleName")))
	} else {
		provider = credentials.NewStaticCredentialsProvider(nonEmpty(cloudCredential(entry, "accessKeyId")), nonEmpty(cloudCredential(entry, "accessKeySecret")))
	}
	timeout := time.Duration(integer(entry["timeout"], 600000)) * time.Millisecond
	internal := entry["internal"] == true
	config := oss.LoadDefaultConfig().WithRegion(strings.TrimPrefix(region, "oss-")).
		WithUseInternalEndpoint(internal).WithCredentialsProvider(provider).WithSignatureVersion(oss.SignatureVersionV4).
		WithHttpClient(&http.Client{Transport: transport, Timeout: timeout, CheckRedirect: rejectCloudRedirect})
	host := bucket + "." + region
	if internal {
		host += "-internal"
	}
	endpoint := url.URL{Scheme: "https", Host: host + ".aliyuncs.com"}
	if domain := nonEmpty(entry["domain"]); domain != "" {
		config.WithEndpoint(domain).WithUseCName(true)
		parsed, _ := url.Parse(domain)
		endpoint = *parsed
	}
	return &ossBackend{bucket: bucket, visibility: visibility, acl: entry["supportsACL"] != false,
		endpoint: endpoint, provider: provider, client: oss.NewClient(config)}
}

func rejectCloudRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (b *ossBackend) put(ctx context.Context, key string, body io.ReadSeeker, size int64, exclusive, private bool) error {
	visibility := b.visibility
	if private {
		if !b.acl && visibility == "public" {
			return ErrInvalidVisibility
		}
		visibility = "private"
	}
	request := &oss.PutObjectRequest{Bucket: &b.bucket, Key: &key, Body: body, ContentLength: &size}
	if b.acl {
		request.Acl = ossACL(visibility)
	}
	if exclusive {
		request.ForbidOverwrite = oss.Ptr("true")
	}
	_, err := b.client.PutObject(ctx, request)
	return err
}

func (b *ossBackend) get(ctx context.Context, key string) (io.ReadCloser, Metadata, error) {
	result, err := b.client.GetObject(ctx, &oss.GetObjectRequest{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return nil, Metadata{}, err
	}
	metadata := Metadata{Size: -1, ModifiedAt: oss.ToTime(result.LastModified).UTC()}
	if result.Headers.Get("Content-Length") != "" {
		metadata.Size = result.ContentLength
	}
	return result.Body, metadata, nil
}

func (b *ossBackend) metadata(ctx context.Context, key string) (Metadata, error) {
	result, err := b.client.HeadObject(ctx, &oss.HeadObjectRequest{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return Metadata{}, err
	}
	return Metadata{Size: result.ContentLength, ModifiedAt: oss.ToTime(result.LastModified).UTC()}, nil
}

func (b *ossBackend) objectVisibility(ctx context.Context, key string) (string, error) {
	if !b.acl {
		return b.visibility, nil
	}
	result, err := b.client.GetObjectAcl(ctx, &oss.GetObjectAclRequest{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return "", err
	}
	acl := oss.ToString(result.ACL)
	if acl == "default" {
		bucket, err := b.client.GetBucketAcl(ctx, &oss.GetBucketAclRequest{Bucket: &b.bucket})
		if err != nil {
			return "", err
		}
		acl = oss.ToString(bucket.ACL)
	}
	if acl == string(oss.ObjectACLPublicRead) || acl == string(oss.ObjectACLPublicReadWrite) {
		return "public", nil
	}
	return "private", nil
}

func (b *ossBackend) setVisibility(ctx context.Context, key, visibility string) error {
	if !b.acl {
		return nil
	}
	_, err := b.client.PutObjectAcl(ctx, &oss.PutObjectAclRequest{Bucket: &b.bucket, Key: &key, Acl: ossACL(visibility)})
	return err
}

func ossACL(visibility string) oss.ObjectACLType {
	if visibility == "public" {
		return oss.ObjectACLPublicRead
	}
	return oss.ObjectACLPrivate
}

func (b *ossBackend) delete(ctx context.Context, key string) error {
	_, err := b.client.DeleteObject(ctx, &oss.DeleteObjectRequest{Bucket: &b.bucket, Key: &key})
	return err
}

func (b *ossBackend) publicURL(key string) (string, error) {
	return appendCloudKey(b.endpoint, key), nil
}

func (b *ossBackend) signedURL(ctx context.Context, key, disposition string, expires time.Duration) (string, error) {
	cred, err := b.provider.GetCredentials(ctx)
	if err != nil {
		return "", err
	}
	expires, err = cloudURLLifetime(expires, cred.Expires != nil, oss.ToTime(cred.Expires))
	if err != nil {
		return "", err
	}
	request := &oss.GetObjectRequest{Bucket: &b.bucket, Key: &key}
	if disposition != "" {
		request.ResponseContentDisposition = &disposition
	}
	result, err := b.client.Presign(ctx, request, oss.PresignExpires(expires))
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

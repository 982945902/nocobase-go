package drive

import (
	"context"
	"io"
	"net/url"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type s3Backend struct {
	region, endpoint, bucket, cdn, visibility string
	encryption                                types.ServerSideEncryption
	pathStyle, acl                            bool
	client                                    func() (*s3.Client, error)
}

func newS3Backend(entry map[string]any, bucket, region, visibility string) *s3Backend {
	b := &s3Backend{region: region, bucket: bucket, visibility: visibility,
		endpoint: nonEmpty(entry["endpoint"]), cdn: nonEmpty(entry["cdnUrl"]),
		encryption: types.ServerSideEncryption(nonEmpty(entry["encryption"])),
		pathStyle:  entry["forcePathStyle"] == true, acl: entry["supportsACL"] != false}
	key := nonEmpty(cloudCredential(entry, "accessKeyId"))
	secret := nonEmpty(cloudCredential(entry, "secretAccessKey"))
	b.client = sync.OnceValues(func() (*s3.Client, error) {
		var cfg aws.Config
		if key != "" && secret != "" {
			cfg = aws.Config{Region: region, Credentials: credentials.NewStaticCredentialsProvider(key, secret, "")}
		} else {
			var err error
			cfg, err = awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(region))
			if err != nil {
				return nil, err
			}
		}
		return s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.UsePathStyle = b.pathStyle
			if b.endpoint != "" {
				o.BaseEndpoint = aws.String(b.endpoint)
			}
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}), nil
	})
	return b
}

func (b *s3Backend) put(ctx context.Context, key string, body io.ReadSeeker, size int64, exclusive, private bool) error {
	visibility := b.visibility
	if private {
		if !b.acl && visibility == "public" {
			return ErrInvalidVisibility
		}
		visibility = "private"
	}
	client, err := b.client()
	if err != nil {
		return err
	}
	request := &s3.PutObjectInput{Bucket: &b.bucket, Key: &key, Body: body, ContentLength: &size, ServerSideEncryption: b.encryption}
	if b.acl {
		request.ACL = s3ACL(visibility)
	}
	if exclusive {
		request.IfNoneMatch = aws.String("*")
	}
	_, err = client.PutObject(ctx, request)
	return err
}

func (b *s3Backend) get(ctx context.Context, key string) (io.ReadCloser, Metadata, error) {
	client, err := b.client()
	if err != nil {
		return nil, Metadata{}, err
	}
	result, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return nil, Metadata{}, err
	}
	metadata := Metadata{Size: -1, ModifiedAt: aws.ToTime(result.LastModified).UTC()}
	if result.ContentLength != nil {
		metadata.Size = *result.ContentLength
	}
	return result.Body, metadata, nil
}

func (b *s3Backend) metadata(ctx context.Context, key string) (Metadata, error) {
	client, err := b.client()
	if err != nil {
		return Metadata{}, err
	}
	result, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return Metadata{}, err
	}
	return Metadata{Size: aws.ToInt64(result.ContentLength), ModifiedAt: aws.ToTime(result.LastModified).UTC()}, nil
}

func (b *s3Backend) objectVisibility(ctx context.Context, key string) (string, error) {
	if !b.acl {
		return b.visibility, nil
	}
	client, err := b.client()
	if err != nil {
		return "", err
	}
	result, err := client.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return "", err
	}
	for _, grant := range result.Grants {
		if grant.Grantee != nil && aws.ToString(grant.Grantee.URI) == "http://acs.amazonaws.com/groups/global/AllUsers" &&
			(grant.Permission == types.PermissionRead || grant.Permission == types.PermissionFullControl) {
			return "public", nil
		}
	}
	return "private", nil
}

func (b *s3Backend) setVisibility(ctx context.Context, key, visibility string) error {
	if !b.acl {
		return nil
	}
	client, err := b.client()
	if err != nil {
		return err
	}
	_, err = client.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: &b.bucket, Key: &key, ACL: s3ACL(visibility)})
	return err
}

func s3ACL(visibility string) types.ObjectCannedACL {
	if visibility == "public" {
		return types.ObjectCannedACLPublicRead
	}
	return types.ObjectCannedACLPrivate
}

func (b *s3Backend) delete(ctx context.Context, key string) error {
	client, err := b.client()
	if err != nil {
		return err
	}
	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b.bucket, Key: &key})
	return err
}

func (b *s3Backend) publicURL(key string) (string, error) {
	if b.cdn != "" {
		base, ok := parsePublicURL(b.cdn)
		if !ok {
			return "", ErrURLUnavailable
		}
		return base.ResolveReference(&url.URL{Path: key}).String(), nil
	}
	params := s3.EndpointParameters{Bucket: &b.bucket, Region: &b.region, ForcePathStyle: &b.pathStyle}
	if b.endpoint != "" {
		params.Endpoint = &b.endpoint
	}
	endpoint, err := s3.NewDefaultEndpointResolverV2().ResolveEndpoint(context.Background(), params)
	if err != nil {
		return "", err
	}
	return appendCloudKey(endpoint.URI, key), nil
}

func (b *s3Backend) signedURL(ctx context.Context, key, disposition string, expires time.Duration) (string, error) {
	client, err := b.client()
	if err != nil {
		return "", err
	}
	request := &s3.GetObjectInput{Bucket: &b.bucket, Key: &key}
	if disposition != "" {
		request.ResponseContentDisposition = &disposition
	}
	requestCredentials, err := client.Options().Credentials.Retrieve(ctx)
	if err != nil {
		return "", err
	}
	expires, err = cloudURLLifetime(expires, requestCredentials.CanExpire, requestCredentials.Expires)
	if err != nil {
		return "", err
	}
	result, err := s3.NewPresignClient(client).PresignGetObject(ctx, request, s3.WithPresignExpires(expires))
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

type S3Config struct {
	Bucket, Region, Endpoint, AccessKey, SecretKey string
	UsePathStyle                                   bool
}

type S3Client interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	DeleteObjects(context.Context, *s3.DeleteObjectsInput, ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
}

type S3 struct {
	client S3Client
	bucket string
}

const (
	defaultS3OperationTimeout = 30 * time.Second
	maxS3ListPageSize         = 1000
)

// newS3HTTPClient tunes the AWS SDK's own client instead of replacing it: the SDK
// rejects AWS_CA_BUNDLE for any other client type and relies on its redirect policy.
func newS3HTTPClient() *awshttp.BuildableClient {
	return awshttp.NewBuildableClient().
		WithDialerOptions(func(dialer *net.Dialer) {
			dialer.Timeout = 5 * time.Second
		}).
		WithTransportOptions(func(transport *http.Transport) {
			transport.TLSHandshakeTimeout = 5 * time.Second
			transport.ResponseHeaderTimeout = defaultS3OperationTimeout
		})
}

func withDefaultS3Timeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultS3OperationTimeout)
}

func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("S3 bucket is required")
	}
	if (cfg.AccessKey == "") != (cfg.SecretKey == "") {
		return nil, errors.New("S3 access key and secret key must be set together")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	loadOptions := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithHTTPClient(newS3HTTPClient()),
	}
	if cfg.AccessKey != "" || cfg.SecretKey != "" {
		loadOptions = append(
			loadOptions,
			awsconfig.WithCredentialsProvider(
				credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
			),
		)
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), loadOptions...)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.UsePathStyle || cfg.Endpoint != ""
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
	})
	return NewS3WithClient(client, cfg.Bucket), nil
}

func NewS3WithClient(client S3Client, bucket string) *S3 { return &S3{client: client, bucket: bucket} }

func (s *S3) Put(ctx context.Context, key string, r io.Reader) error {
	if err := validateKey(key, false); err != nil {
		return err
	}
	opCtx, cancel := withDefaultS3Timeout(ctx)
	defer cancel()
	_, err := s.client.PutObject(opCtx, &s3.PutObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), Body: r})
	if err != nil {
		return fmt.Errorf("put S3 blob: %w", err)
	}
	return nil
}

func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := validateKey(key, false); err != nil {
		return nil, err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if isS3NotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get S3 blob: %w", err)
	}
	return out.Body, nil
}

func (s *S3) ListPages(
	ctx context.Context,
	prefix string,
	pageSize int,
	fn func([]Object) (bool, error),
) error {
	return s.ListPagesFrom(ctx, prefix, "", pageSize, fn)
}

func (s *S3) ListPagesFrom(
	ctx context.Context,
	prefix, startAfter string,
	pageSize int,
	fn func([]Object) (bool, error),
) error {
	normalized, err := normalizePrefix(prefix)
	if err != nil {
		return err
	}
	if pageSize <= 0 || pageSize > maxS3ListPageSize {
		pageSize = DefaultListPageSize
	}
	var token, after *string
	if startAfter != "" {
		after = aws.String(startAfter)
	}
	seen := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pageCtx, cancel := withDefaultS3Timeout(ctx)
		out, err := s.client.ListObjectsV2(
			pageCtx,
			&s3.ListObjectsV2Input{
				Bucket:            aws.String(s.bucket),
				Prefix:            aws.String(normalized),
				ContinuationToken: token,
				StartAfter:        after,
				MaxKeys:           aws.Int32(int32(pageSize)),
			},
		)
		cancel()
		if err != nil {
			return fmt.Errorf("list S3 blobs: %w", err)
		}
		if fn == nil {
			return nil
		}
		truncated := aws.ToBool(out.IsTruncated)
		var next string
		if truncated {
			next = aws.ToString(out.NextContinuationToken)
			if next == "" {
				return errors.New("list S3 blobs: truncated response missing continuation token")
			}
			if seen[next] {
				return errors.New("list S3 blobs: continuation token cycle")
			}
			seen[next] = true
		}
		for start := 0; start < len(out.Contents); start += pageSize {
			end := min(start+pageSize, len(out.Contents))
			page := make([]Object, 0, end-start)
			for _, obj := range out.Contents[start:end] {
				item := Object{Key: aws.ToString(obj.Key), Size: aws.ToInt64(obj.Size)}
				if obj.LastModified != nil {
					item.ModTime = obj.LastModified.UTC()
				}
				page = append(page, item)
			}
			cont, err := fn(page)
			if err != nil {
				return err
			}
			if !cont {
				return nil
			}
		}
		if !truncated {
			return nil
		}
		after = nil
		token = aws.String(next)
	}
}

func (s *S3) Delete(ctx context.Context, key string) error {
	if err := validateKey(key, false); err != nil {
		return err
	}
	opCtx, cancel := withDefaultS3Timeout(ctx)
	defer cancel()
	_, err := s.client.DeleteObject(opCtx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("delete S3 blob: %w", err)
	}
	return nil
}

func (s *S3) DeletePrefix(ctx context.Context, prefix string) error {
	return s.ListPages(ctx, prefix, maxS3ListPageSize, func(page []Object) (bool, error) {
		if len(page) == 0 {
			return true, nil
		}
		ids := make([]types.ObjectIdentifier, 0, len(page))
		for _, obj := range page {
			ids = append(ids, types.ObjectIdentifier{Key: aws.String(obj.Key)})
		}
		batchCtx, cancel := withDefaultS3Timeout(ctx)
		out, err := s.client.DeleteObjects(
			batchCtx,
			&s3.DeleteObjectsInput{
				Bucket: aws.String(s.bucket),
				Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)},
			},
		)
		cancel()
		if err != nil {
			return false, fmt.Errorf("delete S3 blob prefix: %w", err)
		}
		if len(out.Errors) != 0 {
			return false, fmt.Errorf("delete S3 blob prefix: %s", aws.ToString(out.Errors[0].Code))
		}
		return true, nil
	})
}

func isS3NotFound(err error) bool {
	if errors.Is(err, ErrNotFound) {
		return true
	}
	var api smithy.APIError
	return errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound")
}

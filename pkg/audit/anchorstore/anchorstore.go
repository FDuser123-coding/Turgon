// Package anchorstore keeps signed audit anchors (pkg/audit) outside
// Turgon's database: in a local file (one JSON line each), or as one
// object each in an S3-compatible bucket. A bucket with S3 Object Lock in
// compliance mode (or a GCS bucket with a locked retention policy, through
// its S3 interoperability) makes every anchor immutable for its retention,
// even to the bucket's owner.
package anchorstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/fduser123-coding/turgon/pkg/audit"
)

// Store appends anchors and lists them, oldest first.
type Store interface {
	Append(ctx context.Context, a audit.Anchor) error
	List(ctx context.Context) ([]audit.Anchor, error)
}

// Open returns the store at dest: s3://bucket/prefix, or a file path.
// The S3 client is configured the AWS way (environment, shared config,
// workload identity); AWS_ENDPOINT_URL_S3 points it at another
// S3-compatible service, such as MinIO or https://storage.googleapis.com.
func Open(ctx context.Context, dest string) (Store, error) {
	rest, ok := strings.CutPrefix(dest, "s3://")
	if !ok {
		if dest == "" {
			return nil, errors.New("anchors: give a file path or s3://bucket/prefix")
		}
		return File(dest), nil
	}
	bucket, prefix, _ := strings.Cut(rest, "/")
	if bucket == "" {
		return nil, fmt.Errorf("anchors: %q names no bucket", dest)
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("anchors: %w", err)
	}
	custom := os.Getenv("AWS_ENDPOINT_URL_S3") != "" || os.Getenv("AWS_ENDPOINT_URL") != ""
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		// Path-style works with every S3-compatible service.
		o.UsePathStyle = custom
	})
	return &Bucket{Client: client, Name: bucket, Prefix: strings.Trim(prefix, "/"), NoOverwrite: !custom}, nil
}

// File is an anchors file, one JSON anchor per line.
type File string

func (f File) Append(_ context.Context, a audit.Anchor) error {
	line, err := json.Marshal(a)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(string(f), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.Write(append(line, '\n')); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func (f File) List(_ context.Context) ([]audit.Anchor, error) {
	file, err := os.Open(string(f))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return audit.ReadAnchors(file)
}

// S3API is the part of the S3 client a Bucket uses.
type S3API interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// Bucket keeps each anchor as its own object, named so that listing
// returns them in order: <prefix>/<seq, 20 digits>-<time>.json. An object
// is never overwritten: a new anchor is a new name.
type Bucket struct {
	Client S3API
	Name   string
	Prefix string
	// NoOverwrite sends If-None-Match: *, so S3 refuses to replace an
	// object of the same name. Not every S3-compatible service takes it.
	NoOverwrite bool
}

func (b *Bucket) key(a audit.Anchor) string {
	name := fmt.Sprintf("%020d-%s.json", a.Seq, a.Time.UTC().Format("20060102T150405.000000Z"))
	if b.Prefix == "" {
		return name
	}
	return b.Prefix + "/" + name
}

func (b *Bucket) Append(ctx context.Context, a audit.Anchor) error {
	body, err := json.Marshal(a)
	if err != nil {
		return err
	}
	in := &s3.PutObjectInput{
		Bucket: aws.String(b.Name), Key: aws.String(b.key(a)), Body: bytes.NewReader(body),
		ContentType: aws.String("application/json"),
	}
	if b.NoOverwrite {
		in.IfNoneMatch = aws.String("*")
	}
	_, err = b.Client.PutObject(ctx, in)
	if err != nil {
		return fmt.Errorf("anchors: put s3://%s/%s: %w", b.Name, b.key(a), err)
	}
	return nil
}

func (b *Bucket) List(ctx context.Context) ([]audit.Anchor, error) {
	prefix := b.Prefix
	if prefix != "" {
		prefix += "/"
	}
	var keys []string
	var token *string
	for {
		out, err := b.Client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(b.Name), Prefix: aws.String(prefix), ContinuationToken: token})
		if err != nil {
			return nil, fmt.Errorf("anchors: list s3://%s/%s: %w", b.Name, prefix, err)
		}
		for _, o := range out.Contents {
			if k := aws.ToString(o.Key); strings.HasSuffix(k, ".json") {
				keys = append(keys, k)
			}
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	sort.Strings(keys)
	anchors := make([]audit.Anchor, 0, len(keys))
	for _, k := range keys {
		out, err := b.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(b.Name), Key: aws.String(k)})
		if err != nil {
			return nil, fmt.Errorf("anchors: get s3://%s/%s: %w", b.Name, k, err)
		}
		data, err := io.ReadAll(io.LimitReader(out.Body, 64<<10))
		out.Body.Close()
		if err != nil {
			return nil, err
		}
		var a audit.Anchor
		if err := json.Unmarshal(data, &a); err != nil {
			return nil, fmt.Errorf("anchors: s3://%s/%s is not an anchor: %w", b.Name, k, err)
		}
		anchors = append(anchors, a)
	}
	return anchors, nil
}

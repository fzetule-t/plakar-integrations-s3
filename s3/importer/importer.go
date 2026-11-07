/*
 * Copyright (c) 2023 Gilles Chehade <gilles@poolp.org>
 *
 * Permission to use, copy, modify, and distribute this software for any
 * purpose with or without fee is hereby granted, provided that the above
 * copyright notice and this permission notice appear in all copies.
 *
 * THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
 * WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
 * MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
 * ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
 * WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
 * ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
 * OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.
 */

package importer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/encrypt"

	"github.com/PlakarKorp/integration-sdk"
	"github.com/PlakarKorp/integration-sdk/location"
	"github.com/PlakarKorp/integrations/s3/common"
	"github.com/PlakarKorp/kloset/connectors"
	"github.com/PlakarKorp/kloset/objects"
)

type S3Importer struct {
	minioClient *minio.Client

	bucket         string
	host           string
	scanDir        string
	includePaths   []string
	withStatObject bool
	ssec           encrypt.ServerSide
}

func init() {
	_ = integration.RegisterImporter("s3", 0, NewS3Importer)
}

func connect(endpoint string, region string, useSsl, insecure bool, accessKeyID, secretAccessKey string) (*minio.Client, error) {
	transport, err := minio.DefaultTransport(useSsl)
	if err != nil {
		return nil, err
	}

	if useSsl && insecure {
		transport.TLSClientConfig.InsecureSkipVerify = true
	}

	creds := credentials.NewChainCredentials(
		[]credentials.Provider{
			&credentials.Static{Value: credentials.Value{AccessKeyID: accessKeyID, SecretAccessKey: secretAccessKey, SessionToken: "", SignerType: credentials.SignatureV4}},
			&credentials.IAM{},
		},
	)

	client, err := minio.New(endpoint, &minio.Options{
		Creds:     creds,
		Secure:    useSsl,
		Transport: transport,
		Region:    region,
	})
	if err != nil {
		return nil, err
	}

	client.SetAppInfo("plakar", "v1.1.0")

	return client, nil
}

func NewS3Importer(ctx context.Context, opts *integration.Options, name string, config map[string]string) (integration.Importer, error) {
	target := config["location"]

	includePathsStr, ok := config["includePaths"]

	var includePaths []string
	if ok && includePathsStr != "" {
		for _, path := range strings.Split(includePathsStr, ",") {
			includePaths = append(includePaths, strings.TrimSpace(path))
		}
		log.Printf("NewS3Importer - includePaths: %v", includePaths)
	}

	withStatObjectStr, ok := config["withStatObject"]

	var withStatObject bool
	if ok && withStatObjectStr != "" {
		withStatObject = (withStatObjectStr == "true")
	} else {
		withStatObject = true
	}
	log.Printf("NewS3Importer - withStatObject: %v", withStatObject)

	var accessKey string
	if tmp, ok := config["access_key"]; ok {
		accessKey = tmp
	}

	var secretAccessKey string
	if tmp, ok := config["secret_access_key"]; ok {
		secretAccessKey = tmp
	}

	useSsl := true
	if value, ok := config["use_tls"]; ok {
		tmp, err := strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("invalid use_tls value")
		}
		useSsl = tmp
	}

	insecure := false
	if value, ok := config["tls_insecure_no_verify"]; ok {
		tmp, err := strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("invalid tls_insecure_no_verify value")
		}
		insecure = tmp
	}

	virtualHost := false
	if value, ok := config["virtual_host"]; ok {
		tmp, err := strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("invalid virtual_host value")
		}
		virtualHost = tmp
	}

	endpoint := config["endpoint"]
	region := config["region"]

	var port string
	if tmp, ok := config["port"]; ok {
		port = tmp
	}

	var root string
	if tmp, ok := config["root"]; ok {
		root = tmp
	}

	var ssec encrypt.ServerSide
	if value, ok := config["sse_customer_key"]; ok && value != "" {
		keyBytes, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, fmt.Errorf("invalid sse_customer_key: must be base64-encoded: %w", err)
		}
		ssec, err = encrypt.NewSSEC(keyBytes)
		if err != nil {
			return nil, fmt.Errorf("invalid sse_customer_key: %w", err)
		}
	}

	parsed, err := url.Parse(target)
	if err != nil {
		return nil, err
	}

	if parsed.Port() == "" && port != "" {
		parsed.Host = fmt.Sprintf("%s:%s", parsed.Host, port)
	}

	var bucket, scanDir, host string
	if virtualHost {
		if endpoint == "" {
			return nil, errors.New("missing endpoint when virtual_host=true")
		}

		bucket, host, err = common.SplitVirtualHost(parsed.Host, endpoint)
		if err != nil {
			return nil, err
		}

		scanDir, err = common.VirtualHostPrefix(parsed.Path, root)
		if err != nil {
			return nil, err
		}
	} else {
		if endpoint != "" {
			if parsed.Host != endpoint {
				parsed.Path = path.Join(parsed.Host, parsed.Path)
				parsed.Host = endpoint
			}
		}
		host = parsed.Host

		bucket, scanDir, err = common.SplitPathStyle(parsed.Path, root)
		if err != nil {
			return nil, err
		}
	}

	if bucket == "" || host == "" {
		return nil, errors.New("failed to parse the location: bucket name or host name are empty")
	}

	if !strings.HasPrefix(scanDir, "/") {
		scanDir = "/" + scanDir
	}

	conn, err := connect(host, region, useSsl, insecure, accessKey, secretAccessKey)
	if err != nil {
		return nil, err
	}

	return &S3Importer{
		bucket:         bucket,
		scanDir:        scanDir,
		includePaths:   includePaths,
		withStatObject: withStatObject,
		minioClient:    conn,
		host:           host,
		ssec:           ssec,
	}, nil
}

func (p *S3Importer) Root() string          { return p.scanDir }
func (p *S3Importer) Origin() string        { return path.Join(p.host, p.bucket) }
func (p *S3Importer) Type() string          { return "s3" }
func (p *S3Importer) Flags() location.Flags { return 0 }

func (p *S3Importer) Ping(ctx context.Context) error {
	ok, err := p.minioClient.BucketExists(ctx, p.bucket)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("bucket does not exist")
	}
	return nil
}

// BACKUP
func (p *S3Importer) Import(ctx context.Context, records chan<- *integration.Record, results <-chan *integration.Result) (map[string]string, error) {
	if p.withStatObject {
		return nil, p.ImportWithStats(ctx, records, results)
	} else {
		return nil, p.ImportWithoutStat(ctx, records, results)
	}
}

// BACKUP No stat
func (p *S3Importer) ImportWithoutStat(ctx context.Context, records chan<- *integration.Record, results <-chan *integration.Result) error {
	defer close(records)
	log.Printf("S3Importer.ImportWithoutStats START")
	startTime := time.Now()

	prefixes := p.includePaths
	if len(prefixes) == 0 {
		prefixes = []string{p.scanDir}
	}

	var listErr error

	objectNb := 0
	for _, prefix := range prefixes {
		prefix = strings.Trim(prefix, "/")
		if prefix != "" {
			prefix += "/"
		}

		listopts := minio.ListObjectsOptions{
			Prefix:    prefix,
			Recursive: true,
		}

		log.Printf(
			"S3Importer.Import.ListObjectsOptions.prefix: %s, recursive: %t",
			listopts.Prefix,
			listopts.Recursive,
		)

		for object := range p.minioClient.ListObjects(ctx, p.bucket, listopts) {
			if object.Err != nil {
				listErr = object.Err
				continue // per documentation, we have to drain the channel
			}

			// Some backend actually return _folders_, which they
			// shouldn't so just skip over those.
			if strings.HasSuffix(object.Key, "/") {
				continue
			}

			fi := objects.FileInfo{
				Lname:    path.Base("/" + object.Key),
				Lsize:    object.Size,
				Lmode:    0o700,
				LmodTime: object.LastModified,
				Ldev:     1,
			}
			objectNb++

			records <- connectors.NewRecord("/"+object.Key, "", fi, nil, func() (io.ReadCloser, error) {
				return p.minioClient.GetObject(ctx, p.bucket, object.Key, minio.GetObjectOptions{ServerSideEncryption: p.ssec})
			})
		}
	}

	log.Printf("S3Importer.ImportWithoutStat END, objectNb: %d, duration:  %.2f sec", objectNb, time.Since(startTime).Seconds())

	return listErr
}

// BACKUP with stats
func (p *S3Importer) ImportWithStats(ctx context.Context, records chan<- *connectors.Record, results <-chan *connectors.Result) error {
	defer close(records)

	const statWorkerNb = 16
	log.Printf("S3Importer.ImportWithStats START, statWorkerNb: %d", statWorkerNb)
	startTime := time.Now()

	type statJob struct {
		key string
		fi  objects.FileInfo
	}

	jobs := make(chan statJob, statWorkerNb*2)

	var workers sync.WaitGroup
	workers.Add(statWorkerNb)

	// StatObject worker pool.
	for range statWorkerNb {
		go func() {
			defer workers.Done()

			for {
				select {
				case <-ctx.Done():
					return

				case job, ok := <-jobs:
					if !ok {
						return
					}

					stat, err := p.minioClient.StatObject(
						ctx,
						p.bucket,
						job.key,
						minio.StatObjectOptions{
							ServerSideEncryption: p.ssec,
						},
					)

					var xattr []string
					if err != nil {
						log.Printf("StatObject FAILED key=%s err=%v", job.key, err)
					} else {
						// log.Printf("StatObject OK key=%s", job.key)
						if b, marshalErr := json.Marshal(stat); marshalErr == nil {
							xattr = []string{string(b)}
						}
					}

					key := job.key

					record := integration.NewRecord("/"+key, "", job.fi, xattr, func() (io.ReadCloser, error) {
						return p.minioClient.GetObject(ctx, p.bucket, key, minio.GetObjectOptions{ServerSideEncryption: p.ssec})
					})

					select {
					case records <- record:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}

	prefixes := p.includePaths
	if len(prefixes) == 0 {
		prefixes = []string{p.scanDir}
	}

	var listErr error

	objectNb := 0
	for _, prefix := range prefixes {
		prefix = strings.Trim(prefix, "/")
		if prefix != "" {
			prefix += "/"
		}

		listopts := minio.ListObjectsOptions{
			Prefix:    prefix,
			Recursive: true,
		}

		log.Printf(
			"S3Importer.ImportWithStats.ListObjectsOptions.prefix: %s, recursive: %t",
			listopts.Prefix,
			listopts.Recursive,
		)

		for object := range p.minioClient.ListObjects(ctx, p.bucket, listopts) {
			if object.Err != nil {
				listErr = object.Err
				continue // per documentation, we have to drain the channel
			}

			// Some backend actually return _folders_, which they
			// shouldn't so just skip over those.
			if strings.HasSuffix(object.Key, "/") {
				continue
			}

			fi := integration.FileInfo{
				Lname:    path.Base("/" + object.Key),
				Lsize:    object.Size,
				Lmode:    0o700,
				LmodTime: object.LastModified,
				Ldev:     1,
			}

			records <- integration.NewRecord("/"+object.Key, "", fi, nil, func() (io.ReadCloser, error) {
				return p.minioClient.GetObject(ctx, p.bucket, object.Key, minio.GetObjectOptions{ServerSideEncryption: p.ssec})
			})

			objectNb++

			select {
			case jobs <- statJob{
				key: object.Key,
				fi:  fi,
			}:
			case <-ctx.Done():
				close(jobs)
				workers.Wait()
				return nil, ctx.Err()
			}
		}
	}

	close(jobs)
	workers.Wait()

	log.Printf("S3Importer.ImportWithStats END, statWorkerNb: %d, objectNb: %d, duration:  %.2f sec", statWorkerNb, objectNb, time.Since(startTime).Seconds())

	return nil, listErr
}

func (p *S3Importer) Close(ctx context.Context) error {
	return nil
}

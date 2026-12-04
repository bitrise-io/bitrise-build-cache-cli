package kv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bitrise-io/go-utils/v2/retry"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// ErrCacheNotFound ...
	ErrCacheNotFound        = errors.New("no cache archive found for the provided keys")
	ErrCacheUnauthenticated = errors.New("unauthenticated")
)

// ErrFileExistsAndNotWritable ...
var ErrFileExistsAndNotWritable = errors.New("file already exists and is not writable")

func (c *Client) DownloadFileFromBuildCache(ctx context.Context, fileName, key string) error {
	c.logger.Debugf("Downloading %s", fileName)

	_, err := c.DownloadFile(ctx, fileName, key, 0, false, false, false)

	return err
}

func (c *Client) DownloadStreamFromBuildCache(ctx context.Context, destination io.Writer, key string) error {
	c.logger.Debugf("Downloading %s", key)

	return c.downloadStream(ctx, destination, key)
}

// nolint: nestif
func (c *Client) DownloadFile(ctx context.Context, filePath, key string, fileMode os.FileMode, isDebugLogMode, skipExisting, forceOverwrite bool) (bool, error) {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return false, fmt.Errorf("create directory: %w", err)
	}

	if fileMode == 0 {
		fileMode = 0o666
	}

	if fileInfo, err := os.Stat(filePath); err == nil {
		if skipExisting {
			return true, nil
		}

		ownerWritable := (fileInfo.Mode().Perm() & 0o200) != 0
		if !ownerWritable {
			if !forceOverwrite {
				return false, ErrFileExistsAndNotWritable
			}

			if err := os.Chmod(filePath, 0o666); err != nil {
				return false, fmt.Errorf("force overwrite - failed to change existing file permissions: %w", err)
			}

			if err := os.Remove(filePath); err != nil {
				return false, fmt.Errorf("force overwrite - failed to remove existing file: %w", err)
			}
		}
	}

	file, err := os.OpenFile(filePath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		if isDebugLogMode {
			c.logFilePathDebugInfo(filePath)
		}

		return false, fmt.Errorf("create %q: %w", filePath, err)
	}
	defer file.Close()

	return false, c.downloadStream(ctx, file, key)
}

func (c *Client) DownloadStream(ctx context.Context, destination io.Writer, key string) error {
	if c.compression == nil {
		return c.downloadStream(ctx, destination, key)
	}

	return c.downloadCompressed(ctx, destination, key)
}

// idleResetReader restarts the idle timer on every read, so only a stalled stream is cancelled, not a slow one.
type idleResetReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (i *idleResetReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	i.timer.Reset(i.idle)

	return n, err //nolint:wrapcheck
}

// downloadCompressed starts over on every retry: the server's read offsets count uncompressed bytes, so a
// partly received zstd stream cannot be resumed. The server's hash header describes the uncompressed blob,
// so it is checked on the decoded bytes (see decodeInto for what destination holds after a failure). A fixed deadline
// would make blobs that stream slower than it undownloadable, hence the idle timeout.
func (c *Client) downloadCompressed(ctx context.Context, destination io.Writer, key string) error {
	name := compressedNamePrefix + key

	idleWindow := c.downloadIdleTimeout
	if idleWindow <= 0 {
		idleWindow = defaultDownloadIdleTimeout
	}

	var compressed bytes.Buffer
	expectedHash := ""

	downloadErr := retry.Times(c.downloadRetry).Wait(c.downloadRetryWait).WithSleeper(ctxSleeper{done: ctx.Done()}).TryWithAbort(func(attempt uint) (error, bool) {
		if ctx.Err() != nil {
			return ctx.Err(), true
		}

		compressed.Reset()

		if attempt == 0 {
			c.logger.TDebugf("Downloading %s", name)
		} else {
			c.logger.TInfof("%d. attempt to download %s from the start", attempt+1, name)
		}

		idleCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		idle := time.AfterFunc(idleWindow, cancel)
		defer idle.Stop()

		kvReader, err := c.initiateGet(idleCtx, c.logger, name, 0)
		if err != nil {
			c.attemptFailureLogf(ctx.Err() != nil)("Failed to download stream: attempt %d: initiate get: %s", attempt+1, err)

			return fmt.Errorf("create kv get client (with key %s): %w", name, err), true
		}
		defer kvReader.Close()

		if _, copyErr := io.Copy(&compressed, &idleResetReader{r: kvReader, timer: idle, idle: idleWindow}); copyErr != nil {
			return c.classifyCopyErr(ctx, copyErr, kvReader.auth, attempt)
		}

		expectedHash = strings.TrimPrefix(kvReader.Metadata()["x-flare-blob-validation-sha256"], "blob/")

		return nil, false
	})
	if downloadErr != nil {
		//nolint: wrapcheck
		return downloadErr
	}

	decoded, err := c.compression.decodeInto(destination, compressed.Bytes(), func(decoded int64, fileHash string) error {
		if expectedHash == "" || expectedHash == fileHash {
			return nil
		}

		return fmt.Errorf(
			"downloaded file hash mismatch for key %q: expected %s, got %s (decoded %d bytes from %d, cache-operation-id=%q, invocation-id=%q)",
			key, expectedHash, fileHash, decoded, compressed.Len(), c.cacheOperationID, c.invocationID,
		)
	})
	if err != nil {
		return err
	}

	c.logger.TDebugf("Decompressed %s: %d -> %d bytes", key, compressed.Len(), decoded)

	return nil
}

func (c *Client) downloadStream(ctx context.Context, destination io.Writer, key string) error {
	var offset int64
	var totalBytes int64
	var attempts uint

	hasher := sha256.New()
	multiWriter := io.MultiWriter(hasher, destination)
	expectedHash := ""

	downloadErr := retry.Times(c.downloadRetry).Wait(c.downloadRetryWait).WithSleeper(ctxSleeper{done: ctx.Done()}).TryWithAbort(func(attempt uint) (error, bool) {
		if ctx.Err() != nil {
			return ctx.Err(), true
		}

		attempts = attempt + 1
		if attempt == 0 {
			c.logger.TDebugf("Downloading %s", key)
		} else {
			c.logger.TInfof("%d. attempt to download %s with offset %d", attempt+1, key, offset)
		}

		timeoutCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()

		kvReader, err := c.initiateGet(timeoutCtx, c.logger, key, offset)
		if err != nil {
			c.attemptFailureLogf(ctx.Err() != nil)("Failed to download stream: attempt %d: initiate get: %s", attempt+1, err)

			return fmt.Errorf("create kv get client (with key %s): %w", key, err), true
		}
		defer kvReader.Close()

		n, copyErr := io.Copy(multiWriter, kvReader)
		totalBytes += n
		if copyErr != nil {
			offset += n

			return c.classifyCopyErr(ctx, copyErr, kvReader.auth, attempt)
		}

		expectedHash = kvReader.Metadata()["x-flare-blob-validation-sha256"]
		expectedHash = strings.TrimPrefix(expectedHash, "blob/")

		return nil, false
	})
	if downloadErr != nil {
		//nolint: wrapcheck
		return downloadErr
	}

	if expectedHash != "" {
		fileHash := hex.EncodeToString(hasher.Sum(nil))
		if expectedHash != fileHash {
			return fmt.Errorf(
				"downloaded file hash mismatch for key %q: expected %s, got %s (received %d bytes across %d attempt(s), retried offset %d, cache-operation-id=%q, invocation-id=%q)",
				key, expectedHash, fileHash,
				totalBytes, attempts, offset,
				c.cacheOperationID, c.invocationID,
			)
		}

		c.logger.TDebugf("Downloaded %s hash matches expected: %s", key, expectedHash)
	}

	return nil
}

func (c *Client) classifyCopyErr(parent context.Context, copyErr error, sentAuth string, attempt uint) (error, bool) {
	if st, ok := status.FromError(copyErr); ok && st.Code() == codes.NotFound {
		return ErrCacheNotFound, true
	}
	if c.tripAuth(parent, copyErr, sentAuth) {
		return ErrCacheUnauthenticated, true
	}

	parentDone := parent.Err() != nil
	c.attemptFailureLogf(parentDone)("Failed to download stream: attempt %d: %s", attempt+1, copyErr)

	// An idle stall or attempt timeout also ends the attempt and must retry; only a done parent aborts.
	return fmt.Errorf("download archive: %w", copyErr), parentDone
}

func (c *Client) attemptFailureLogf(parentDone bool) func(format string, args ...any) {
	if parentDone {
		return c.logger.Debugf
	}

	return c.logger.Warnf
}

type ctxSleeper struct {
	done <-chan struct{}
}

func (s ctxSleeper) Sleep(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
	case <-s.done:
	}
}

func (c *Client) logFilePathDebugInfo(filePath string) {
	fileInfo, err := os.Stat(filePath)
	if err == nil {
		c.logger.Debugf("    File already exists - permissions: %s\n", fileInfo.Mode().String())

		if stat, ok := fileInfo.Sys().(*syscall.Stat_t); ok {
			c.logger.Debugf("    Owner UID: %d Owner GID: %d\n", stat.Uid, stat.Gid)
		}
	}

	dirPath := filepath.Dir(filePath)
	dirInfo, err := os.Stat(dirPath)
	if err == nil {
		c.logger.Debugf("    Containing dir permissions: %s\n", dirInfo.Mode().String())
		if stat, ok := dirInfo.Sys().(*syscall.Stat_t); ok {
			c.logger.Debugf("    Owner UID: %d Owner GID: %d\n", stat.Uid, stat.Gid)
		}
	}
}

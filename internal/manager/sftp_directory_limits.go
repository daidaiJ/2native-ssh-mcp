package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/pkg/sftp"
)

// maxDirectoryTransferTasks bounds how many per-file tasks one directory
// transfer may plan. Planning stays ahead of execution (for accurate total
// progress), so an unbounded walker on an anomalous tree could exhaust
// memory; fail clearly instead and ask the caller to split the tree.
const maxDirectoryTransferTasks = 100000

var errDirectoryTransferLimit = errors.New("directory transfer task limit exceeded")

func collectLocalTransferTasks(ctx context.Context, localRoot, remoteRoot string, limit int) ([]transferTask, int64, error) {
	var tasks []transferTask
	var total int64
	err := filepath.WalkDir(localRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			return nil
		}
		if len(tasks) >= limit {
			return errDirectoryTransferLimit
		}
		rel, relErr := filepath.Rel(localRoot, p)
		if relErr != nil {
			return relErr
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		relSlash := filepath.ToSlash(rel)
		tasks = append(tasks, transferTask{
			local:  p,
			remote: remoteRoot + "/" + relSlash,
			rel:    relSlash,
			size:   info.Size(),
		})
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return tasks, total, nil
}

func collectRemoteTransferTasks(ctx context.Context, sftpClient *sftp.Client, remoteRoot, localRoot string, limit int) ([]transferTask, int64, error) {
	var tasks []transferTask
	var total int64
	walker := sftpClient.Walk(remoteRoot)
	for walker.Step() {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		if walker.Err() != nil {
			return nil, 0, walker.Err()
		}
		path := walker.Path()
		info := walker.Stat()
		if info == nil || info.IsDir() {
			continue
		}
		rel := strings.TrimPrefix(path, remoteRoot)
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			continue
		}
		if len(tasks) >= limit {
			return nil, 0, errDirectoryTransferLimit
		}
		tasks = append(tasks, transferTask{
			local:  filepath.Join(localRoot, filepath.FromSlash(rel)),
			remote: path,
			rel:    rel,
			size:   info.Size(),
		})
		total += info.Size()
	}
	return tasks, total, nil
}

func directoryLimitError(local bool, limit int) error {
	side := "Remote"
	if local {
		side = "Local"
	}
	verb := "downloading"
	if local {
		verb = "uploading"
	}
	code := CodeSFTPError
	if local {
		code = CodeLocalFileReadFailed
	}
	return newToolError(code,
		fmt.Sprintf("%s directory contains more than %d files; split it into smaller directories or archive it before %s", side, limit, verb), false)
}

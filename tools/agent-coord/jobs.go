package main

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// compactJobs gzips every month's jobs file but current's, and drops months
// older than keep before current.
func compactJobs(dir, current string, keep int) error {
	parts := strings.SplitN(current, "-", 2)
	year, err1 := strconv.Atoi(parts[0])
	month, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return fmt.Errorf("bad month %q", current)
	}
	first := year*12 + month - 1 - (keep - 1)
	cutoff := fmt.Sprintf("%04d-%02d", first/12, first%12+1)
	paths, err := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	if err != nil {
		return err
	}
	sort.Strings(paths)
	for _, path := range paths {
		base := filepath.Base(path)
		name := strings.SplitN(base, ".", 2)[0]
		if !monthPattern.MatchString(name) {
			continue
		}
		if name < cutoff {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		} else if filepath.Ext(base) == ".jsonl" && name != current {
			if err := gzipMonth(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// gzipMonth compresses path to path.gz (appending to an existing .gz: a
// month that had both keeps both parts), then removes path.
func gzipMonth(path string) error {
	target := path + ".gz"
	partial := target + ".tmp"
	out, err := os.OpenFile(partial, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		out.Close()
		os.Remove(partial)
		return err
	}
	write := func(src io.Reader) error {
		zw, err := gzip.NewWriterLevel(out, gzip.BestCompression)
		if err != nil {
			return err
		}
		if _, err := io.Copy(zw, src); err != nil {
			return err
		}
		return zw.Close()
	}
	in, err := os.Open(path)
	if err != nil {
		return fail(err)
	}
	err = write(in)
	in.Close()
	if err != nil {
		return fail(err)
	}
	if old, err := os.Open(target); err == nil {
		zr, err := gzip.NewReader(old)
		if err == nil {
			err = write(zr)
		}
		old.Close()
		if err != nil {
			return fail(err)
		}
	}
	if err := out.Close(); err != nil {
		os.Remove(partial)
		return err
	}
	if err := os.Rename(partial, target); err != nil {
		return err
	}
	return os.Remove(path)
}

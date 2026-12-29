// This file implements the concurrency test matrix: many goroutines writing
// through one configured logger produce complete, dense, valid JSONL records,
// and readers calling Logger/RootDir/ProcessDir never race with Configure and
// Close.
package logging

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
)

// newLoggerForWriter builds a logger over a writer the test owns directly.
func newLoggerForWriter(w *writer) *slog.Logger {
	return slog.New(newJSONLHandler(w, slog.LevelDebug, "test"))
}

func TestConcurrentWritesStayWellFormed(t *testing.T) {
	const goroutines, per = 8, 40
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, MaxBytes: 1 << 20, MaxFiles: 8}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("conc")

	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < per; i++ {
				logger.Info("concurrent", "g", g, "i", i)
			}
		}(g)
	}
	close(start)
	wg.Wait()
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	lines := readLines(t, pdir)
	if len(lines) != goroutines*per {
		t.Fatalf("got %d records, want %d", len(lines), goroutines*per)
	}
	pairs := make(map[string]int, goroutines*per)
	for i, line := range lines {
		r := decodeLine(t, line)
		wantString(t, r, "msg", "concurrent")
		// seq is dense and in file order: one mutex serializes every write.
		wantNumber(t, r, "seq", float64(i+1))
		key := fmt.Sprintf("%v/%v", r["g"], r["i"])
		pairs[key]++
	}
	if len(pairs) != goroutines*per {
		t.Fatalf("got %d distinct (g,i) records, want %d", len(pairs), goroutines*per)
	}
	for key, n := range pairs {
		if n != 1 {
			t.Fatalf("record %s written %d times", key, n)
		}
	}
}

func TestConcurrentConfigureAndLoggerAccess(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				Logger("reader").Info("racing", "worker", i)
				_ = RootDir()
				_ = ProcessDir()
				_ = L()
				_ = FromContext(context.Background())
				_ = Resolve(context.Background())
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		if i%2 == 0 {
			if err := Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		} else if err := Configure(Options{Dir: dir}); err != nil {
			t.Errorf("Configure: %v", err)
		}
	}
	close(stop)
	wg.Wait()
	if err := Close(); err != nil {
		t.Fatalf("final Close: %v", err)
	}
}

func TestConcurrentContextLoggersAreIndependent(t *testing.T) {
	const workers = 4
	var wg sync.WaitGroup
	writers := make([]*writer, workers)
	dirs := make([]string, workers)
	for i := 0; i < workers; i++ {
		dirs[i] = t.TempDir()
		writers[i] = newWriter(dirs[i], DefaultMaxBytes, DefaultMaxFiles)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			logger := slog.New(newJSONLHandler(writers[i], slog.LevelInfo, fmt.Sprintf("worker-%d", i)))
			ctx := WithLogger(context.Background(), logger)
			for j := 0; j < 20; j++ {
				FromContext(ctx).Info("worker record", "j", j)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		if err := writers[i].Close(); err != nil {
			t.Fatalf("close writer %d: %v", i, err)
		}
		records := readRecords(t, dirs[i])
		if len(records) != 20 {
			t.Fatalf("worker %d wrote %d records, want 20", i, len(records))
		}
		wantString(t, records[0], "component", fmt.Sprintf("worker-%d", i))
	}
	// The process-wide logger stayed discard throughout.
	if RootDir() != "" {
		t.Fatal("context loggers configured the process logger")
	}
}

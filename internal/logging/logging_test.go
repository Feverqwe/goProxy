package logging

import (
	"bytes"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type testLoggerConfig struct{}

func (testLoggerConfig) GetAccessLogPath() string { return "" }
func (testLoggerConfig) GetMaxLogSize() int       { return 1 }
func (testLoggerConfig) GetMaxLogFiles() int      { return 1 }
func (testLoggerConfig) GetLogLevelInt() int      { return LogLevelInfo }

func loggerWithWriter(writer io.Writer) *Logger {
	l := NewLogger(testLoggerConfig{})
	l.mu.Lock()
	l.fileLogger.fileLogger = log.New(writer, "", 0)
	l.mu.Unlock()
	return l
}

func TestLoggerCloseDrainsAndRejectsLateMessages(t *testing.T) {
	var output bytes.Buffer
	l := loggerWithWriter(&output)
	for range 100 {
		l.Printf("accepted")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(output.String(), "accepted\n"); count != 100 {
		t.Fatalf("flushed %d messages, want 100", count)
	}
	l.Printf("after close")
	l.Reconfigure(testLoggerConfig{})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "after close") {
		t.Fatal("logger accepted a message after close")
	}
}

func TestLoggerConcurrentCloseAndWrites(t *testing.T) {
	l := loggerWithWriter(io.Discard)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			for range 1000 {
				l.Printf("message")
			}
		})
		wg.Go(func() {
			<-start
			if err := l.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
}

type delayedLogMessage struct {
	started chan struct{}
	release chan struct{}
}

func (message delayedLogMessage) String() string {
	close(message.started)
	<-message.release
	return "late message"
}

func TestLoggerCloseDuringFormatting(t *testing.T) {
	var output bytes.Buffer
	logger := loggerWithWriter(&output)
	message := delayedLogMessage{started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(message.release) })
	defer release()
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		logger.Error("%s", message)
	}()
	select {
	case <-message.started:
	case <-time.After(time.Second):
		t.Fatal("logger did not start formatting")
	}

	closed := make(chan error, 1)
	go func() { closed <- logger.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("closing the logger waited on message formatting")
	}
	release()
	select {
	case <-logged:
	case <-time.After(time.Second):
		t.Fatal("late log call did not finish")
	}
	if output.Len() != 0 {
		t.Fatal("message was written after the logger closed")
	}
}

type blockedLogWriter struct {
	started chan struct{}
	release chan struct{}
}

func (w blockedLogWriter) Write(p []byte) (int, error) {
	close(w.started)
	<-w.release
	return len(p), nil
}

type namedLogConfig struct {
	testLoggerConfig
	path string
}

func (cfg namedLogConfig) GetAccessLogPath() string { return cfg.path }

func TestLoggerReconfigureWhileOutputIsBlocked(t *testing.T) {
	writer := blockedLogWriter{started: make(chan struct{}), release: make(chan struct{})}
	logger := loggerWithWriter(writer)
	defer logger.Close()
	release := sync.OnceFunc(func() { close(writer.release) })
	defer release()

	logger.Info("block the previous writer")
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("logger did not start writing")
	}

	path := filepath.Join(t.TempDir(), "reload.log")
	accepted := make(chan struct{})
	go func() {
		logger.Reconfigure(namedLogConfig{path: path})
		logger.Info("accepted after reload")
		close(accepted)
	}()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("blocked output held up reconfiguration or accepting a log message")
	}

	release()
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "accepted after reload") {
		t.Fatalf("new log file did not receive queued message: %q", output)
	}
}

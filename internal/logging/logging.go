package logging

import (
	"fmt"
	"log"
	"strings"
	"sync"
)

type Logger struct {
	logLevelInt int
	fileLogger  *FileLogger
	writing     *FileLogger
	mu          sync.RWMutex
	logChan     chan string
	wg          sync.WaitGroup
	closed      bool
	closeOnce   sync.Once
	closeErr    error
}

type ConfigProvider interface {
	GetAccessLogPath() string
	GetMaxLogSize() int
	GetMaxLogFiles() int
	GetLogLevelInt() int
}

const (
	LogLevelDebug = 4
	LogLevelInfo  = 3
	LogLevelWarn  = 2
	LogLevelError = 1
	LogLevelNone  = 0
	LogBufferSize = 100000
)

func NewLogger(config ConfigProvider) *Logger {
	fileLogger, err := NewFileLogger(config)
	if err != nil {
		log.Printf("Failed to create file logger: %v, falling back to stdout", err)
		fileLogger = nil
	}

	l := &Logger{
		logLevelInt: config.GetLogLevelInt(),
		fileLogger:  fileLogger,
		logChan:     make(chan string, LogBufferSize),
	}

	l.wg.Add(1)
	go l.startWorker()

	return l
}

func (l *Logger) startWorker() {
	defer l.wg.Done()
	for msg := range l.logChan {
		l.mu.Lock()
		writer := l.fileLogger
		l.writing = writer
		l.mu.Unlock()
		if writer == nil {
			log.Printf("%s", msg)
			continue
		}
		writer.Printf("%s", msg)

		l.mu.Lock()
		l.writing = nil
		replaced := l.fileLogger != writer
		l.mu.Unlock()
		if replaced {
			writer.Close()
		}
	}
}

func (l *Logger) Printf(format string, v ...interface{}) {
	msg := fmt.Sprintf(format, v...)
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		return
	}

	select {
	case l.logChan <- msg:
	default:
		// pass
	}
}

func (l *Logger) ShouldLog(level int) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return level <= l.logLevelInt
}

func (l *Logger) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		writer := l.fileLogger
		close(l.logChan)
		l.mu.Unlock()
		l.wg.Wait()

		if writer != nil {
			l.closeErr = writer.Close()
		}
	})
	return l.closeErr
}

func (l *Logger) Debug(format string, v ...interface{}) {
	if l.ShouldLog(LogLevelDebug) {
		l.Printf("[DEBUG] "+format, v...)
	}
}

func (l *Logger) Info(format string, v ...interface{}) {
	if l.ShouldLog(LogLevelInfo) {
		l.Printf("[INFO] "+format, v...)
	}
}

func (l *Logger) Warn(format string, v ...interface{}) {
	if l.ShouldLog(LogLevelWarn) {
		l.Printf("[WARN] "+format, v...)
	}
}

func (l *Logger) Error(format string, v ...interface{}) {
	if l.ShouldLog(LogLevelError) {
		l.Printf("[ERROR] "+format, v...)
	}
}

func (l *Logger) Reconfigure(config ConfigProvider) {
	newFileLogger, err := NewFileLogger(config)
	if err != nil {
		log.Printf("Failed to reconfigure file logger: %v", err)
		return
	}

	level := config.GetLogLevelInt()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		newFileLogger.Close()
		return
	}
	oldFileLogger := l.fileLogger
	// If a write is in flight, the worker will close the replaced writer.
	closeOld := oldFileLogger != nil && oldFileLogger != l.writing
	l.logLevelInt = level
	l.fileLogger = newFileLogger
	l.mu.Unlock()

	if closeOld {
		oldFileLogger.Close()
	}
}

type GoproxyLoggerAdapter struct {
	logger *Logger
}

func (g *GoproxyLoggerAdapter) Printf(msg string, v ...interface{}) {
	cleanMsg := strings.TrimSpace(msg)
	switch {
	case strings.Contains(cleanMsg, "WARN:"):
		g.logger.Warn(cleanMsg, v...)
	case strings.Contains(cleanMsg, "INFO:"):
		g.logger.Info(cleanMsg, v...)
	default:
		g.logger.Error(cleanMsg, v...)
	}
}

func NewGoproxyLoggerAdapter(logger *Logger) *GoproxyLoggerAdapter {
	return &GoproxyLoggerAdapter{logger: logger}
}

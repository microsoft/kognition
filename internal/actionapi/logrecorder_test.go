// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"fmt"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// logRecorder captures what the server logs, so tests can check what it says and what it
// never says.
type logRecorder struct {
	logs *observer.ObservedLogs
	l    *zap.Logger
}

func newLogRecorder() *logRecorder {
	core, logs := observer.New(zapcore.DebugLevel)
	return &logRecorder{logs: logs, l: zap.New(core)}
}

func (r *logRecorder) logger() *zap.Logger { return r.l }

// all returns each entry as its message followed by its fields, rendered as text.
func (r *logRecorder) all() []string {
	var out []string
	for _, entry := range r.logs.All() {
		line := entry.Message
		for key, value := range entry.ContextMap() {
			line += fmt.Sprintf(" %s=%v", key, value)
		}
		out = append(out, line)
	}
	return out
}

func (r *logRecorder) messagesContaining(text string) []string {
	var out []string
	for _, line := range r.all() {
		if strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

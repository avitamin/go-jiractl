package testjira

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Matcher identifies one canonical request without retaining credentials or payloads.
type Matcher struct {
	Method  string
	Path    string
	JQL     string
	StartAt *int
}

// Expectation narrows a scenario to finite canonical requests. Fields are
// order-sensitive unless FieldsAsSet is explicitly selected.
type Expectation struct {
	Match       Matcher
	Fields      []string
	FieldsAsSet bool
	Times       int
}

// FaultStep is a finite, deterministic response override.
type FaultStep struct {
	Status    int
	Body      []byte
	Header    http.Header
	Delay     time.Duration
	Gate      *Gate
	Malformed bool
	Cutoff    int
}

type Fault struct {
	Match Matcher
	Steps []FaultStep
}

type Scenario struct {
	Expectations      []Expectation
	Faults            []Fault
	JournalMaxRecords int
	JournalMaxBytes   int
}

type expectationState struct {
	expectation Expectation
	remaining   int
}

type faultSequence struct {
	match Matcher
	steps []FaultStep
	next  int
}

// Gate blocks handlers until release or request cancellation and supports a bounded Wait.
type Gate struct {
	release chan struct{}
	done    chan struct{}
	once    sync.Once
	doneOne sync.Once
}

func NewGate() *Gate { return &Gate{release: make(chan struct{}), done: make(chan struct{})} }

func (g *Gate) Release() {
	if g != nil {
		g.once.Do(func() { close(g.release) })
	}
}

func (g *Gate) Wait(ctx context.Context) error {
	if g == nil {
		return errors.New("nil gate")
	}
	select {
	case <-g.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *Gate) block(ctx context.Context) bool {
	if g == nil {
		return true
	}
	defer g.doneOne.Do(func() { close(g.done) })
	select {
	case <-g.release:
		return true
	case <-ctx.Done():
		return false
	}
}

func cloneStep(in FaultStep) FaultStep {
	out := in
	out.Body = append([]byte(nil), in.Body...)
	out.Header = in.Header.Clone()
	return out
}

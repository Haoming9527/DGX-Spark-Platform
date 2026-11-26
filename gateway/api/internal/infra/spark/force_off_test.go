package spark

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Haoming9527/dgx-spark-platform/gateway/api/internal/admission"
	"github.com/Haoming9527/dgx-spark-platform/gateway/api/internal/infra/power"
)

const (
	emergencyRequest = "11111111-1111-4111-8111-111111111111"
	emergencyActor   = "22222222-2222-4222-8222-222222222222"
)

type emergencyJournal struct {
	record []byte
}

func (j *emergencyJournal) save(state safetyState) error {
	raw, err := json.Marshal(state)
	j.record = raw
	return err
}
func (*emergencyJournal) close() {}

type emergencyPlug struct {
	state        string
	commands     []string
	sensorReads  int
	failAck      bool
	failReadback bool
}

func (p *emergencyPlug) read(context.Context) (meterReading, error) {
	p.sensorReads++
	return meterReading{}, errors.New("power sensor unavailable")
}

func (p *emergencyPlug) relay(_ context.Context, command string) (string, error) {
	p.commands = append(p.commands, command)
	if command == "OFF" {
		p.state = "OFF"
		if p.failAck {
			return "", errors.New("acknowledgement lost")
		}
	} else if command != "" {
		return "", errors.New("unexpected relay mutation")
	} else if p.state == "OFF" && p.failReadback {
		return "", errors.New("readback lost")
	}
	return p.state, nil
}
func (*emergencyPlug) healthy(context.Context) error { return nil }
func (*emergencyPlug) disconnected() <-chan struct{} { return nil }
func (*emergencyPlug) close()                        {}

// Construct offline dependencies directly so tests never start a hardware monitor.
func emergencyController(t *testing.T, plug meterConnection) (*Controller, *emergencyJournal) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	j := &emergencyJournal{}
	c := &Controller{
		ctx: ctx, cancel: cancel, now: time.Now, wait: pause,
		config: Config{ControlKey: "test-control", ShutdownError: "Missing shutdown calibration."},
		connect: func(context.Context, power.Config) (meterConnection, error) { return plug, nil },
		journal: j, state: safetyState{Version: 1}, admission: admission.New(),
		slot: make(chan struct{}, 1), requests: make(map[string]*Operation),
	}
	t.Cleanup(c.Close)
	return c, j
}

func TestForceOffWithoutSSHOrPowerSensor(t *testing.T) {
	for _, tc := range []struct {
		name, status          string
		failAck, failReadback bool
	}{
		{name: "confirmed", status: "succeeded"},
		{name: "lost acknowledgement", status: "unknown", failAck: true},
		{name: "lost readback", status: "unknown", failReadback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plug := &emergencyPlug{state: "ON", failAck: tc.failAck, failReadback: tc.failReadback}
			c, j := emergencyController(t, plug)
			release, ok := c.admission.Enter()
			if !ok {
				t.Fatal("expected to admit a request before cutoff")
			}
			defer release()

			op, httpStatus, _, reason := c.Start("force_off", emergencyRequest, emergencyActor)
			if httpStatus != 202 {
				t.Fatalf("force off refused: %d %s", httpStatus, reason)
			}
			c.workers.Wait()
			if c.operation.Status != tc.status {
				t.Fatalf("got %s: %s", c.operation.Status, c.operation.Message)
			}
			mutations := slices.DeleteFunc(slices.Clone(plug.commands), func(s string) bool { return s == "" })
			if !slices.Equal(mutations, []string{"OFF"}) || plug.sensorReads != 0 {
				t.Fatalf("relay commands %q, sensor reads %d", plug.commands, plug.sensorReads)
			}
			if tc.status == "succeeded" && plug.commands[len(plug.commands)-1] != "" {
				t.Fatal("cutoff succeeded without a relay readback")
			}
			if active, reason := c.admission.Snapshot(); active != 1 || reason == "" {
				t.Fatalf("unexpected admission state: %d active, reason %q", active, reason)
			}
			var recovered safetyState
			if err := decodeState(j.record, &recovered); err != nil {
				t.Fatalf("cannot reload emergency journal: %v", err)
			}
			if recovered.Requests[recovered.LastOperation].ID != op.ID {
				t.Fatal("emergency operation missing from journal")
			}
			countBeforeRetry := len(plug.commands)
			retry, httpStatus, _, _ := c.Start("force_off", emergencyRequest, emergencyActor)
			c.workers.Wait()
			if httpStatus != 202 || retry.ID != op.ID || len(plug.commands) != countBeforeRetry {
				t.Fatal("duplicate emergency request was not idempotent")
			}
		})
	}
}

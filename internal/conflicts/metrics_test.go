//go:build !lite

package conflicts

import (
	"io"
	"log/slog"
	"reflect"
	"testing"
)

// TestRegisterMetrics_AllInstrumentsNonNil asserts that registerMetrics leaves
// no field of Metrics nil.
//
// The instruments are interfaces, so an unregistered field is a nil interface
// and the first call site to touch it segfaults — far from the registration
// that actually forgot it. That is not hypothetical: bindingConflicts was
// registered inside the error branch of the counter above it, so it was only
// ever populated when that neighbor failed to register. On the healthy path it
// stayed nil and scoreBindings panicked, crash-looping the process.
//
// Reflection rather than an explicit field list is the point: a new instrument
// is covered the moment it is added to the struct, without anyone remembering
// to extend this test.
func TestRegisterMetrics_AllInstrumentsNonNil(t *testing.T) {
	s := &Scorer{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.registerMetrics()

	v := reflect.ValueOf(s.metrics)
	for i := range v.NumField() {
		f := v.Field(i)
		if f.Kind() != reflect.Interface {
			t.Fatalf("Metrics.%s is %s, not an instrument interface; this test assumes every field is one",
				v.Type().Field(i).Name, f.Kind())
		}
		if f.IsNil() {
			t.Errorf("Metrics.%s is nil after registerMetrics; any call site touching it will panic",
				v.Type().Field(i).Name)
		}
	}
}

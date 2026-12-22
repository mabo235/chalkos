package deliver

import (
	"reflect"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

func TestCheckedReportsRefusal(t *testing.T) {
	ct, err := sdk.SchemaContract(nil, schematest.Files(t, schematest.Builtin), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, want, err := sdk.CheckWithReport(t.Context(), ct, "w1", nil)
	if err == nil {
		t.Fatal("expected missing config refusal")
	}
	calls := 0
	out := Output{Checked: func(node string, got sdk.CheckReport) {
		calls++
		if node != "w1" || !reflect.DeepEqual(got, want) {
			t.Errorf("got %s %+v, want w1 %+v", node, got, want)
		}
	}}
	if _, err := out.check(t.Context(), ct, "w1", nil); err == nil || calls != 1 {
		t.Errorf("check returned %v, callback called %d times", err, calls)
	}
}

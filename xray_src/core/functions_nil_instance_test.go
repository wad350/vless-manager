package core

import (
	"context"
	"testing"

	xruntime "github.com/xtls/xray-core/core/runtime"
)

func TestInstanceContext(t *testing.T) {
	type parentKey struct{}
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), parentKey{}, "retained"))
	defer cancel()
	if FromContext(parent) != nil {
		t.Fatal("unexpected instance in parent context")
	}
	instance := xruntime.NewInstance(parent)
	defer instance.Close()
	ctx := instance.Ctx
	if FromContext(ctx) != instance || ctx.Value(parentKey{}) != "retained" {
		t.Fatal("factory lost instance or parent context value")
	}
	cancel()
	if ctx.Err() != context.Canceled {
		t.Fatal("factory context lost parent cancellation")
	}
}

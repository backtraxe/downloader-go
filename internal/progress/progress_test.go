package progress

import (
	"context"
	"testing"
)

func TestReport(t *testing.T) {
	var got []string
	ctx := WithReporter(context.Background(), func(message string) {
		got = append(got, message)
	})
	Report(ctx, "第一页")
	Report(ctx, "")
	if len(got) != 1 || got[0] != "第一页" {
		t.Fatalf("messages=%v", got)
	}
}

func TestReportWithoutReporter(t *testing.T) {
	Report(context.Background(), "忽略")
	var nilCtx context.Context
	Report(nilCtx, "忽略")
}

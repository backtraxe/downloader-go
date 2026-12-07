// Package progress 提供基于 context 的轻量进度通知。
//
// 下载后端不依赖 Telegram；Bot 在需要时把 Reporter 放进 context，后端按页
// 汇报批量进度。没有 Reporter 时 Report 是 no-op。
package progress

import "context"

type reporterKey struct{}

// Reporter 接收进度文本。
type Reporter func(message string)

// WithReporter 返回携带进度汇报器的 context。
func WithReporter(ctx context.Context, reporter Reporter) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, reporterKey{}, reporter)
}

// Report 向 context 中的汇报器发送一条进度；未配置时静默忽略。
func Report(ctx context.Context, message string) {
	if ctx == nil || message == "" {
		return
	}
	if reporter, ok := ctx.Value(reporterKey{}).(Reporter); ok && reporter != nil {
		reporter(message)
	}
}
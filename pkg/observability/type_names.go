package observability

import (
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
)

// TypeClassifiers 只接收类型，不接触消息对象。回调应快速、并发安全。
// 输出用于诊断显示，不自动成为指标标签；首次遇到类型时调用，panic 使用安全默认名称。
type TypeClassifiers struct {
	Actor   func(reflect.Type) string
	Message func(reflect.Type) string
}

const maxTypeNames = 256

type typeNameCache struct {
	mu                          sync.Mutex
	actors, messages            map[reflect.Type]string
	errors, overflow, truncated atomic.Uint64
}

// ClassifierStats 表示每类至多 256 个已缓存类型及分类失败，不包含业务对象。
type ClassifierStats struct {
	Actors, Messages            int
	Errors, Overflow, Truncated uint64
}

func (o *Observer) ClassifierStats() ClassifierStats {
	if o == nil {
		return ClassifierStats{}
	}
	c := &o.typeNames
	c.mu.Lock()
	s := ClassifierStats{Actors: len(c.actors), Messages: len(c.messages)}
	c.mu.Unlock()
	s.Errors, s.Overflow, s.Truncated = c.errors.Load(), c.overflow.Load(), c.truncated.Load()
	return s
}

// ActorType 返回有界安全类型名，不调用值的 String 或 Marshal 方法。
func (o *Observer) ActorType(value any) string { return o.classifyType(reflect.TypeOf(value), true) }

// MessageType 返回有界安全类型名，不保留消息引用。
func (o *Observer) MessageType(value any) string { return o.classifyType(reflect.TypeOf(value), false) }

func (o *Observer) classifyType(t reflect.Type, actor bool) string {
	if !o.Enabled() || o.options.Mode < Diagnostics {
		return ""
	}
	c := &o.typeNames
	c.mu.Lock()
	table, classifier := &c.messages, o.options.Classifiers.Message
	if actor {
		table, classifier = &c.actors, o.options.Classifiers.Actor
	}
	if name, found := (*table)[t]; found {
		c.mu.Unlock()
		return name
	}
	if len(*table) == maxTypeNames {
		c.mu.Unlock()
		c.overflow.Add(1)
		return "other"
	}
	if *table == nil {
		*table = make(map[reflect.Type]string)
	}
	name := "<nil>"
	if t != nil {
		name = t.String()
	}
	if len(name) > o.options.MaxStringBytes {
		c.truncated.Add(1)
	}
	name = o.text(name)
	// 先发布安全回退值，分类器重入或并发查询不会等待用户回调。
	(*table)[t] = name
	c.mu.Unlock()
	if classifier == nil {
		return name
	}
	var custom string
	func() {
		defer func() {
			if recover() != nil {
				c.errors.Add(1)
			}
		}()
		custom = classifier(t)
	}()
	if strings.TrimSpace(custom) == "" {
		return name
	}
	if len(custom) > o.options.MaxStringBytes {
		c.truncated.Add(1)
	}
	custom = o.text(custom)
	c.mu.Lock()
	(*table)[t] = custom
	c.mu.Unlock()
	return custom
}

// LogFields 可传给标准 slog 或 Vivid Logger 的结构化字段参数；只关联显式身份。
func LogFields(source TraceContext) []any {
	if !source.IsValid() {
		return nil
	}
	return []any{slog.String("trace_id", source.TraceString()), slog.String("span_id", source.SpanString()), slog.Bool("trace_sampled", source.IsSampled())}
}

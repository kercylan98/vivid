package serialization

import (
	"errors"
	"fmt"
)

// ErrEncodeLimit 表示编码超过输出字节、集合元素或递归深度预算。
var ErrEncodeLimit = errors.New("serialization: encode limit exceeded")

// ErrNonCanonicalMapKey 表示 map 键存在 NaN 或不同键具有相同的编码表示。
var ErrNonCanonicalMapKey = errors.New("serialization: map key has no unique canonical encoding")

// EncodeLimits 限制同一 Writer 的累计编码资源，零字段表示不限制对应资源。
type EncodeLimits struct {
	MaxDepth    uint32
	MaxElements uint64
	MaxBytes    uint64
}

// WriterOptions 控制字段编码；多份配置以最后一份为准。
// Deterministic 递归按键的编码字节排序 map，不改变条目格式。
// 确定性模式未指定深度或元素预算时，分别使用 64 层和 1<<20 个元素。
// 自定义 MessageCodec 仍须自行保证输出确定，并遵守回调中的资源使用约定。
type WriterOptions struct {
	Deterministic bool
	Limits        EncodeLimits
}

func (w *Writer) configure(options []WriterOptions) {
	if len(options) == 0 {
		return
	}
	w.options = options[len(options)-1]
	if w.options.Deterministic {
		if w.options.Limits.MaxDepth == 0 {
			w.options.Limits.MaxDepth = 64
		}
		if w.options.Limits.MaxElements == 0 {
			w.options.Limits.MaxElements = 1 << 20
		}
	}
}

func (w *Writer) enterDepth() bool {
	limit := w.options.Limits.MaxDepth
	if limit == 0 {
		return true
	}
	if w.depth >= limit {
		w.encodeLimit("depth", uint64(limit))
		return false
	}
	w.depth++
	return true
}

func (w *Writer) leaveDepth() {
	if w.options.Limits.MaxDepth != 0 {
		w.depth--
	}
}

func (w *Writer) reserveElements(n uint64) bool {
	limit := w.options.Limits.MaxElements
	if limit == 0 {
		return true
	}
	if n > limit-w.elements {
		w.encodeLimit("elements", limit)
		return false
	}
	w.elements += n
	return true
}

func (w *Writer) encodeLimit(resource string, limit uint64) {
	if w.err == nil {
		w.err = fmt.Errorf("%w: %s exceeds %d", ErrEncodeLimit, resource, limit)
	}
}

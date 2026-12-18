package vivid

import "github.com/kercylan98/vivid/internal/serialization"

type (
	// Codec 定义外部消息体的编解码逻辑，消息类型标识由框架处理。
	Codec         = serialization.Codec
	Reader        = serialization.Reader
	Writer        = serialization.Writer
	DecodeLimits  = serialization.DecodeLimits
	WriterOptions = serialization.WriterOptions
	EncodeLimits  = serialization.EncodeLimits
)

// ErrDecodeLimit 表示解码超出资源预算，可通过 errors.Is 判断。
var ErrDecodeLimit = serialization.ErrDecodeLimit

// ErrEncodeLimit 表示编码超出输出、集合元素或深度预算。
var ErrEncodeLimit = serialization.ErrEncodeLimit

// ErrNonCanonicalMapKey 表示确定性编码无法为 map 键提供唯一表示。
var ErrNonCanonicalMapKey = serialization.ErrNonCanonicalMapKey

// DefaultDecodeLimits 返回默认解码预算。
func DefaultDecodeLimits() DecodeLimits { return serialization.DefaultDecodeLimits() }

// NewReader 创建独立的字段读取器，可选预算以最后一份为准，读取期间输入数据应保持不变。
func NewReader(data []byte, limits ...DecodeLimits) *Reader {
	return serialization.NewReader(data, limits...)
}

// NewWriter 创建独立的字段写入器。
func NewWriter(options ...WriterOptions) *Writer { return serialization.NewWriter(options...) }

package remoting

import (
	"errors"
	"net"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/utils"
)

const handshakeTimeout = 10 * time.Second

var errExpectedHandshakeFrame = errors.New("expected handshake frame")

type Handshake struct {
	AdvertiseAddr string
	Channel       uint8
	Channels      uint8
}

func (h *Handshake) Send(conn net.Conn) (err error) {
	if err = conn.SetWriteDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.SetWriteDeadline(time.Time{})) }()
	frame := NewHandshakeFrame(h.AdvertiseAddr)
	frame.ControlData = []byte{3, h.Channel, uint8(businessChannels(int(h.Channels)))}
	_, err = frame.WriteTo(conn)
	return
}

func (h *Handshake) Wait(conn net.Conn) (err error) {
	if err = conn.SetReadDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return err
	}
	defer func() {
		if resetErr := conn.SetReadDeadline(time.Time{}); resetErr != nil {
			err = errors.Join(err, resetErr)
		}
	}()

	header := make([]byte, frameHeaderSize)
	frame, err := ReadFrame(conn, header, FrameReadLimits{
		MaxControlLen: maxFrameControlLen,
		MaxDataLen:    maxHandshakeDataLen,
	})
	if err != nil {
		return err
	}
	if frame.Type != FrameCtrlHandshake {
		return errExpectedHandshakeFrame
	}
	if len(frame.ControlData) != 3 || frame.ControlData[0] != 3 || frame.ControlData[2] < 1 || frame.ControlData[2] > maxBusinessChannels ||
		(frame.ControlData[1] != controlChannel && frame.ControlData[1] >= frame.ControlData[2]) {
		return vivid.ErrorRemotingHandshake.WithMessage("invalid remoting channel declaration")
	}
	address := string(frame.Data)
	// 握手声明将直接作为端点身份，不接受通配地址或带空白的别名。
	if normalized, ok := utils.NormalizeRemoteAddress(address); !ok || normalized != address {
		return vivid.ErrorRemotingHandshake.WithMessage("invalid remote advertise address: " + address)
	}
	h.AdvertiseAddr = address
	h.Channel, h.Channels = frame.ControlData[1], frame.ControlData[2]
	return nil
}

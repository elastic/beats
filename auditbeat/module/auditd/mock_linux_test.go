// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package auditd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/elastic/go-libaudit/v2"
	"github.com/elastic/go-libaudit/v2/auparse"
)

type MockNetlinkSendReceiver struct {
	mu       sync.Mutex
	messages []syscall.NetlinkMessage
	sendRet  []uint32
	errors   []error
	sent     []syscall.NetlinkMessage

	done chan struct{}
	// replies holds a token once a status request that asks for no ACK has
	// been sent, which is what stopReceiver sends. Receive takes it when it
	// has nothing queued to return.
	replies chan struct{}

	// kernelClose makes Close behave like close(2) on a socket: it does not
	// wake a blocked Receive.
	kernelClose bool
	// blocked is the number of Receive calls waiting for a message.
	blocked atomic.Int32
	// closedUnderReceive is set when Close is called while a Receive waits.
	closedUnderReceive atomic.Bool
}

func NewMock() *MockNetlinkSendReceiver {
	return &MockNetlinkSendReceiver{done: make(chan struct{}), replies: make(chan struct{}, 1)}
}

// closeLikeKernel makes Close leave a blocked Receive waiting, as close(2)
// leaves a blocked recvfrom.
func (n *MockNetlinkSendReceiver) closeLikeKernel() *MockNetlinkSendReceiver {
	n.kernelClose = true
	return n
}

// requestSent notes that msg was sent. Tests queue the replies to the
// requests they expect. They cannot do that for the status request that
// stopReceiver sends to wake the reader, so Receive answers that one itself.
func (n *MockNetlinkSendReceiver) requestSent(msg syscall.NetlinkMessage) {
	if msg.Header.Type != libaudit.AuditGet || msg.Header.Flags&syscall.NLM_F_ACK != 0 {
		return
	}
	select {
	case n.replies <- struct{}{}:
	default:
	}
}

func (n *MockNetlinkSendReceiver) returnACK() *MockNetlinkSendReceiver {
	return n.returnReceiveAckWithSeq(0)
}

func (n *MockNetlinkSendReceiver) returnReceiveAckWithSeq(seq uint32) *MockNetlinkSendReceiver {
	n.messages = append(n.messages, syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{
			Type:  syscall.NLMSG_ERROR,
			Flags: syscall.NLM_F_ACK,
			Seq:   seq,
		},
		Data: make([]byte, 4), // Return code 0 (success).
	})
	return n
}

// returnNACK queues a reply that refuses a request with EPERM.
func (n *MockNetlinkSendReceiver) returnNACK() *MockNetlinkSendReceiver {
	n.messages = append(n.messages, syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{Type: syscall.NLMSG_ERROR},
		Data:   []byte{0xff, 0xff, 0xff, 0xff}, // Return code -1 (-EPERM).
	})
	return n
}

func (n *MockNetlinkSendReceiver) returnSendValue(ret uint32) *MockNetlinkSendReceiver {
	n.sendRet = append(n.sendRet, ret)
	return n
}

func (n *MockNetlinkSendReceiver) returnReceiveError(err error) *MockNetlinkSendReceiver {
	n.errors = append(n.errors, err)
	return n
}

//nolint:unused // it still might be useful for tests in the future
func (n *MockNetlinkSendReceiver) returnDone() *MockNetlinkSendReceiver {
	n.messages = append(n.messages, syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{
			Type:  syscall.NLMSG_DONE,
			Flags: syscall.NLM_F_ACK,
		},
	})
	return n
}

func (n *MockNetlinkSendReceiver) returnStatus() *MockNetlinkSendReceiver {
	status := libaudit.AuditStatus{}
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, status); err != nil {
		panic(err)
	}

	n.messages = append(n.messages, syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{Type: libaudit.AuditGet},
		Data:   buf.Bytes(),
	})
	return n
}

func (n *MockNetlinkSendReceiver) returnMessage(msg ...string) *MockNetlinkSendReceiver {
	for _, m := range msg {
		auditMsg, err := auparse.ParseLogLine(m)
		if err != nil {
			panic(err)
		}

		n.messages = append(n.messages, syscall.NetlinkMessage{
			Header: syscall.NlMsghdr{Type: uint16(auditMsg.RecordType)},
			Data:   []byte(auditMsg.RawData),
		})
	}
	return n
}

func (n *MockNetlinkSendReceiver) Close() error {
	if n.blocked.Load() > 0 {
		n.closedUnderReceive.Store(true)
	}
	close(n.done)
	return nil
}

func (n *MockNetlinkSendReceiver) Send(msg syscall.NetlinkMessage) (uint32, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, msg)
	n.requestSent(msg)
	if len(n.sendRet) > 0 {
		ret := n.sendRet[0]
		n.sendRet = n.sendRet[1:]
		return ret, nil
	}
	return 0, nil
}

func (n *MockNetlinkSendReceiver) SendNoWait(msg syscall.NetlinkMessage) (uint32, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, msg)
	n.requestSent(msg)
	return 0, nil
}

func (n *MockNetlinkSendReceiver) Receive(nonBlocking bool, p libaudit.NetlinkParser) ([]syscall.NetlinkMessage, error) {
	n.mu.Lock()
	switch {
	case len(n.errors) > 0:
		err := n.errors[0]
		n.errors = n.errors[1:]
		n.mu.Unlock()
		return nil, err
	case len(n.messages) > 0:
		msg := n.messages[0]
		n.messages = n.messages[1:]
		n.mu.Unlock()
		return []syscall.NetlinkMessage{msg}, nil
	}
	n.mu.Unlock()

	// Block until closed, or until the status request of stopReceiver is
	// sent. The kernel answers a request on the socket it came from, which
	// wakes a blocked reader; stand in an empty status reply for that.
	n.blocked.Add(1)
	defer n.blocked.Add(-1)
	done := n.done
	if n.kernelClose {
		done = nil
	}
	select {
	case <-done:
		return nil, errors.New("socket closed")
	case <-n.replies:
		return []syscall.NetlinkMessage{{Header: syscall.NlMsghdr{Type: libaudit.AuditGet}}}, nil
	}
}

// sentImmutable reports whether a request to make the audit configuration
// immutable has been sent on n.
func (n *MockNetlinkSendReceiver) sentImmutable() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, msg := range n.sent {
		if msg.Header.Type != libaudit.AuditSet {
			continue
		}
		var status libaudit.AuditStatus
		err := status.FromWireFormat(msg.Data)
		if err != nil {
			continue
		}
		if status.Mask&libaudit.AuditStatusEnabled != 0 && status.Enabled == 2 {
			return true
		}
	}
	return false
}

// unread returns the number of messages queued on n that have not been
// received.
func (n *MockNetlinkSendReceiver) unread() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.messages)
}

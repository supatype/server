package changelog

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
)

// chunkBytes is how much of a packed call one row holds. A reader of the change log may hold hundreds
// of rows at a time, so each is kept small.
const chunkBytes = 32 << 10

// packedHead is the line a packed call begins with: what it needs besides its body and its save.
type packedHead struct {
	DeliveryID string `json:"deliveryId"`
	// Function is the one the call is for. Its save can be in the lane of another, to be sent after it.
	Function string          `json:"function,omitempty"`
	RowKeys  json.RawMessage `json:"rowKeys,omitempty"`
}

// packer compresses calls, one at a time, keeping its buffers between them.
type packer struct {
	out bytes.Buffer
	gz  *gzip.Writer
}

// pack is a call as it is stored: its head, a newline and its body, compressed. The result is good
// until the next call is packed.
func (p *packer) pack(d Delivery) ([]byte, error) {
	head, err := json.Marshal(packedHead{DeliveryID: d.DeliveryID, Function: d.Function, RowKeys: d.RowKeys})
	if err != nil {
		return nil, err
	}
	p.out.Reset()
	if p.gz == nil {
		// BestSpeed is a valid level, which is all this can refuse.
		p.gz, _ = gzip.NewWriterLevel(&p.out, gzip.BestSpeed)
	} else {
		p.gz.Reset(&p.out)
	}
	for _, piece := range [][]byte{head, {'\n'}, d.Body} {
		if _, err := p.gz.Write(piece); err != nil {
			return nil, err
		}
	}
	// Closing writes the end of the stream, so the bytes are taken after it.
	if err := p.gz.Close(); err != nil {
		return nil, err
	}
	return p.out.Bytes(), nil
}

// unpack fills in the parts of a delivery that were packed.
func unpack(stored []byte, d *Delivery) error {
	gz, err := gzip.NewReader(bytes.NewReader(stored))
	if err != nil {
		return fmt.Errorf("unpacking a queued call: %w", err)
	}
	r := bufio.NewReader(gz)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("unpacking a queued call: %w", err)
	}
	var head packedHead
	if err := json.Unmarshal(line, &head); err != nil {
		return fmt.Errorf("unpacking a queued call: %w", err)
	}
	// Our own rows, packed above, so the size they unpack to is one that was held here before.
	body, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("unpacking a queued call: %w", err)
	}
	d.DeliveryID, d.RowKeys, d.Body = head.DeliveryID, head.RowKeys, body
	if head.Function != "" {
		d.Function = head.Function
	}
	return nil
}

// chunkRows feeds a save's calls to COPY as rows, holding one packed call at a time.
type chunkRows struct {
	saveID int64
	calls  orderedCalls
	// room is how many more bytes may be stored, and stored how many were.
	room, stored int64

	packer packer
	// part is the call being cut, left is what of it is not yet handed over and chunk counts what was.
	part, chunk int
	started     bool
	left        []byte
	row         [4]any
	err         error
}

// Next implements pgx.CopyFromSource.
func (c *chunkRows) Next() bool {
	if c.err != nil {
		return false
	}
	if len(c.left) == 0 && !c.pack() {
		return false
	}
	n := min(len(c.left), chunkBytes)
	c.row = [4]any{c.saveID, c.part, c.chunk, c.left[:n]}
	c.left = c.left[n:]
	c.chunk++
	return true
}

// pack moves on to the next call, and reports whether there is one.
func (c *chunkRows) pack() bool {
	if c.started {
		c.part++
	}
	c.started, c.chunk = true, 0
	if c.part >= c.calls.count() {
		return false
	}
	d, err := c.calls.delivery(c.part)
	if err == nil {
		c.left, err = c.packer.pack(d)
	}
	if err != nil {
		c.err = err
		return false
	}
	c.stored += int64(len(c.left))
	if c.stored > c.room {
		c.err = errQueueFull
		return false
	}
	return true
}

// Values implements pgx.CopyFromSource.
func (c *chunkRows) Values() ([]any, error) { return c.row[:], nil }

// Err implements pgx.CopyFromSource.
func (c *chunkRows) Err() error { return c.err }

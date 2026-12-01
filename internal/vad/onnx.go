package vad

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// The Silero model ships as an ONNX file. Reading its weights takes a few
// dozen lines of protobuf wire parsing, which is cheaper to keep than an ONNX
// runtime (cgo plus a shared library per platform) or a protobuf dependency.

var errWire = errors.New("onnx: malformed protobuf")

type tensor struct {
	dims []int
	data []float32
}

func (t tensor) size() int {
	n := 1
	for _, d := range t.dims {
		n *= d
	}
	return n
}

// fields calls fn for every field of one protobuf message, in order. For
// length-delimited fields data holds the bytes; otherwise v holds the value.
func fields(b []byte, fn func(num, typ int, v uint64, data []byte) error) error {
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return errWire
		}
		b = b[n:]
		num, typ := int(key>>3), int(key&7)
		var v uint64
		var data []byte
		switch typ {
		case 0:
			if v, n = binary.Uvarint(b); n <= 0 {
				return errWire
			}
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return errWire
			}
			v, b = binary.LittleEndian.Uint64(b), b[8:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) { // #nosec G115 -- len(b)-n >= 0 once n > 0
				return errWire
			}
			data, b = b[n:n+int(l)], b[n+int(l):] // #nosec G115 -- l <= len(b)-n, checked above
		case 5:
			if len(b) < 4 {
				return errWire
			}
			v, b = uint64(binary.LittleEndian.Uint32(b)), b[4:]
		default:
			return errWire
		}
		if err := fn(num, typ, v, data); err != nil {
			return err
		}
	}
	return nil
}

// onnxConstants returns the float tensors of every Constant node and
// initializer in an ONNX model, by output name, including those inside If
// branches (Silero keeps its 8 kHz and 16 kHz weights in two branches).
func onnxConstants(model []byte) (map[string]tensor, error) {
	out := map[string]tensor{}
	err := fields(model, func(num, typ int, _ uint64, data []byte) error {
		if num == 7 && typ == 2 { // ModelProto.graph
			return walkGraph(data, out)
		}
		return nil
	})
	return out, err
}

func walkGraph(g []byte, out map[string]tensor) error {
	return fields(g, func(num, typ int, _ uint64, data []byte) error {
		switch {
		case num == 1 && typ == 2: // GraphProto.node
			return walkNode(data, out)
		case num == 5 && typ == 2: // GraphProto.initializer
			name, t, err := parseTensor(data)
			if err == nil && t.data != nil {
				out[name] = t
			}
			return err
		}
		return nil
	})
}

func walkNode(n []byte, out map[string]tensor) error {
	var op string
	var outputs []string
	var attrs [][]byte
	err := fields(n, func(num, typ int, _ uint64, data []byte) error {
		if typ != 2 {
			return nil
		}
		switch num {
		case 2: // NodeProto.output
			outputs = append(outputs, string(data))
		case 4: // NodeProto.op_type
			op = string(data)
		case 5: // NodeProto.attribute
			attrs = append(attrs, data)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, a := range attrs {
		var name string
		var value []byte
		err := fields(a, func(num, typ int, _ uint64, data []byte) error {
			if typ != 2 {
				return nil
			}
			switch num {
			case 1: // AttributeProto.name
				name = string(data)
			case 5: // AttributeProto.t
				value = data
			case 6, 11: // AttributeProto.g, graphs: If branches
				return walkGraph(data, out)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if op == "Constant" && name == "value" && value != nil && len(outputs) == 1 {
			_, t, err := parseTensor(value)
			if err != nil {
				return err
			}
			if t.data != nil {
				out[outputs[0]] = t
			}
		}
	}
	return nil
}

// parseTensor reads a TensorProto. Only float32 tensors get data; the rest
// (shape and index constants) come back with nil data.
func parseTensor(b []byte) (string, tensor, error) {
	var name string
	var t tensor
	var dtype uint64
	var raw []byte
	var floats []float32
	err := fields(b, func(num, typ int, v uint64, data []byte) error {
		switch num {
		case 1: // dims, packed or not
			if typ == 0 {
				t.dims = append(t.dims, int(v)) // #nosec G115 -- a dimension of the embedded model, far below MaxInt
				return nil
			}
			for len(data) > 0 {
				d, n := binary.Uvarint(data)
				if n <= 0 {
					return errWire
				}
				t.dims, data = append(t.dims, int(d)), data[n:] // #nosec G115 -- a dimension of the embedded model, far below MaxInt
			}
		case 2:
			dtype = v
		case 4: // float_data, packed or not
			if typ == 5 {
				floats = append(floats, math.Float32frombits(uint32(v))) // #nosec G115 -- wire type 5 is 4 bytes
				return nil
			}
			packed := make([]float32, len(data)/4)
			if _, err := binary.Decode(data, binary.LittleEndian, packed); err != nil {
				return err
			}
			floats = append(floats, packed...)
		case 8:
			name = string(data)
		case 9:
			raw = data
		}
		return nil
	})
	if err != nil || dtype != 1 { // 1 = FLOAT
		return name, t, err
	}
	if raw != nil {
		floats = make([]float32, len(raw)/4)
		if _, err := binary.Decode(raw, binary.LittleEndian, floats); err != nil {
			return name, t, err
		}
	}
	if len(floats) != t.size() {
		return name, t, fmt.Errorf("onnx: tensor %q has %d values for shape %v", name, len(floats), t.dims)
	}
	t.data = floats
	return name, t, nil
}

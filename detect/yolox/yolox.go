// Package yolox runs the YOLOX ONNX export on CPU through ONNX Runtime.
// It needs cgo; the decoding and everything after it is in package
// detect, which does not. Used by tsvdetect to find objects and by
// tsvctl export -redact to hide them.
package yolox

import (
	"fmt"

	ort "github.com/yalue/onnxruntime_go"

	"git.catkin.dev/tauraamui/tsv/detect"
)

// Model is one loaded YOLOX network. It is not safe for concurrent use.
type Model struct {
	Size, Classes int // square input size, number of classes
	in            *ort.Tensor[float32]
	out           *ort.Tensor[float32]
	sess          *ort.AdvancedSession
}

// Load opens the model; ONNX Runtime must be initialised (clip.Init).
func Load(path string, threads int) (*Model, error) {
	ins, outs, err := ort.GetInputOutputInfo(path)
	if err != nil {
		return nil, err
	}
	if len(ins) != 1 || len(outs) != 1 || len(ins[0].Dimensions) != 4 || len(outs[0].Dimensions) != 3 {
		return nil, fmt.Errorf("%s: expected one [1,3,S,S] input and one [1,N,5+C] output", path)
	}
	m := &Model{Size: int(ins[0].Dimensions[2]), Classes: int(outs[0].Dimensions[2]) - 5}
	if m.in, err = ort.NewEmptyTensor[float32](ort.NewShape(1, 3, int64(m.Size), int64(m.Size))); err != nil {
		return nil, err
	}
	if m.out, err = ort.NewEmptyTensor[float32](ort.NewShape(outs[0].Dimensions...)); err != nil {
		return nil, err
	}
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer opts.Destroy()
	if err := opts.SetIntraOpNumThreads(threads); err != nil {
		return nil, err
	}
	m.sess, err = ort.NewAdvancedSession(path, []string{ins[0].Name}, []string{outs[0].Name},
		[]ort.Value{m.in}, []ort.Value{m.out}, opts)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// Detect runs one packed BGR frame of w x h (fitting inside the input).
func (m *Model) Detect(bgr []byte, w, h int, conf float32) ([]detect.Box, error) {
	detect.Letterbox(bgr, w, h, m.Size, m.in.GetData())
	if err := m.sess.Run(); err != nil {
		return nil, err
	}
	return detect.DecodeYOLOX(m.out.GetData(), m.Size, m.Classes, w, h, conf), nil
}

// Close frees the session and its tensors (not ONNX Runtime itself).
func (m *Model) Close() {
	m.sess.Destroy()
	m.in.Destroy()
	m.out.Destroy()
}

package main

import (
	"fmt"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/tauraamui/dragondaemon/tsv/detect"
)

// model runs the YOLOX ONNX export on CPU through ONNX Runtime.
type model struct {
	size, classes int
	in            *ort.Tensor[float32]
	out           *ort.Tensor[float32]
	sess          *ort.AdvancedSession
}

func loadModel(lib, path string, threads int) (*model, error) {
	ort.SetSharedLibraryPath(lib)
	if err := ort.InitializeEnvironment(); err != nil {
		return nil, fmt.Errorf("onnxruntime (%s): %w", lib, err)
	}
	ins, outs, err := ort.GetInputOutputInfo(path)
	if err != nil {
		return nil, err
	}
	if len(ins) != 1 || len(outs) != 1 || len(ins[0].Dimensions) != 4 || len(outs[0].Dimensions) != 3 {
		return nil, fmt.Errorf("%s: expected one [1,3,S,S] input and one [1,N,5+C] output", path)
	}
	m := &model{size: int(ins[0].Dimensions[2]), classes: int(outs[0].Dimensions[2]) - 5}
	if m.in, err = ort.NewEmptyTensor[float32](ort.NewShape(1, 3, int64(m.size), int64(m.size))); err != nil {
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

// detect runs one packed BGR frame of w x h (fitting inside the input).
func (m *model) detect(bgr []byte, w, h int, conf float32) ([]detect.Box, error) {
	detect.Letterbox(bgr, w, h, m.size, m.in.GetData())
	if err := m.sess.Run(); err != nil {
		return nil, err
	}
	return detect.DecodeYOLOX(m.out.GetData(), m.size, m.classes, w, h, conf), nil
}

func (m *model) close() {
	m.sess.Destroy()
	m.in.Destroy()
	m.out.Destroy()
	ort.DestroyEnvironment()
}

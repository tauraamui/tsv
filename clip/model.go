// Package clip runs MobileCLIP-S2 (Apple's image–text embedding model, as
// exported to ONNX by Xenova/transformers.js) through ONNX Runtime: images
// and text become 512-number vectors in one space, so a description can
// be compared with what the camera saw. See package search for how the
// vectors are stored and queried.
//
// The model directory holds onnx/vision_model.onnx, onnx/text_model.onnx
// and tokenizer.json, as published on Hugging Face.
package clip

import (
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"sync"

	ort "github.com/yalue/onnxruntime_go"

	"git.catkin.dev/tauraamui/tsv/search"
)

// Model is the search.Record model id for these vectors.
const Model = search.ModelMobileCLIPS2

// Dims is the length of a vector.
const Dims = 512

// Init loads ONNX Runtime once per process (lib is its shared library).
func Init(lib string) error {
	if ort.IsInitialized() {
		return nil
	}
	ort.SetSharedLibraryPath(lib)
	if err := ort.InitializeEnvironment(); err != nil {
		return fmt.Errorf("onnxruntime (%s): %w", lib, err)
	}
	return nil
}

// Available reports whether dir holds the files a model needs (file is
// "vision_model.onnx" or "text_model.onnx").
func Available(dir, file string) bool {
	_, err := os.Stat(filepath.Join(dir, "onnx", file))
	return err == nil
}

func session(path string, threads int, in, out ort.Value, inName, outName string) (*ort.AdvancedSession, error) {
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer opts.Destroy()
	if err := opts.SetIntraOpNumThreads(threads); err != nil {
		return nil, err
	}
	if err := opts.SetInterOpNumThreads(1); err != nil {
		return nil, err
	}
	return ort.NewAdvancedSession(path, []string{inName}, []string{outName}, []ort.Value{in}, []ort.Value{out}, opts)
}

// ImageModel embeds image crops. It is safe for concurrent use (runs are
// serialised).
type ImageModel struct {
	mu   sync.Mutex
	in   *ort.Tensor[float32]
	out  *ort.Tensor[float32]
	sess *ort.AdvancedSession
}

// LoadImage opens the vision model in dir; Init must have been called.
func LoadImage(dir string, threads int) (*ImageModel, error) {
	m := &ImageModel{}
	var err error
	if m.in, err = ort.NewEmptyTensor[float32](ort.NewShape(1, 3, Size, Size)); err != nil {
		return nil, err
	}
	if m.out, err = ort.NewEmptyTensor[float32](ort.NewShape(1, Dims)); err != nil {
		return nil, err
	}
	m.sess, err = session(filepath.Join(dir, "onnx", "vision_model.onnx"), threads, m.in, m.out, "pixel_values", "image_embeds")
	if err != nil {
		m.in.Destroy()
		m.out.Destroy()
		return nil, err
	}
	return m, nil
}

// Embed returns the normalised vector of a Size x Size image.
func (m *ImageModel) Embed(img *image.RGBA) ([]float32, error) {
	if img.Rect.Dx() != Size || img.Rect.Dy() != Size {
		return nil, errors.New("clip: image must be 256x256")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	Pixels(img, m.in.GetData())
	if err := m.sess.Run(); err != nil {
		return nil, err
	}
	return search.Normalise(append([]float32(nil), m.out.GetData()...)), nil
}

func (m *ImageModel) Close() {
	m.sess.Destroy()
	m.in.Destroy()
	m.out.Destroy()
}

// TextModel embeds descriptions. It is safe for concurrent use.
type TextModel struct {
	mu   sync.Mutex
	tok  *Tokenizer
	in   *ort.Tensor[int64]
	out  *ort.Tensor[float32]
	sess *ort.AdvancedSession
}

// LoadText opens the text model and tokenizer in dir; Init must have
// been called.
func LoadText(dir string, threads int) (*TextModel, error) {
	tok, err := LoadTokenizer(filepath.Join(dir, "tokenizer.json"))
	if err != nil {
		return nil, err
	}
	m := &TextModel{tok: tok}
	if m.in, err = ort.NewEmptyTensor[int64](ort.NewShape(1, Context)); err != nil {
		return nil, err
	}
	if m.out, err = ort.NewEmptyTensor[float32](ort.NewShape(1, Dims)); err != nil {
		return nil, err
	}
	m.sess, err = session(filepath.Join(dir, "onnx", "text_model.onnx"), threads, m.in, m.out, "input_ids", "text_embeds")
	if err != nil {
		m.in.Destroy()
		m.out.Destroy()
		return nil, err
	}
	return m, nil
}

// Embed returns the normalised vector of text.
func (m *TextModel) Embed(text string) ([]float32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy(m.in.GetData(), m.tok.Encode(text))
	if err := m.sess.Run(); err != nil {
		return nil, err
	}
	return search.Normalise(append([]float32(nil), m.out.GetData()...)), nil
}

func (m *TextModel) Close() {
	m.sess.Destroy()
	m.in.Destroy()
	m.out.Destroy()
}

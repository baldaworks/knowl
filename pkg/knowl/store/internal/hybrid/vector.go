package hybrid

import (
	"encoding/binary"
	"math"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// EncodeVector persists finite nonzero normalized float32 with fixed byte order.
func EncodeVector(vector []float32, dimensions int) ([]byte, error) {
	if err := ValidateVector(vector, dimensions); err != nil {
		return nil, err
	}
	encoded := make([]byte, dimensions*4)
	for i, value := range vector {
		binary.LittleEndian.PutUint32(encoded[i*4:], math.Float32bits(value))
	}
	return encoded, nil
}

// DecodeVector fails closed rather than skipping malformed/corrupt stored rows.
func DecodeVector(encoded []byte, dimensions int) ([]float32, error) {
	if dimensions < 1 || dimensions > 4096 || len(encoded) != dimensions*4 {
		return nil, failure(knowl.RetrievalProjectionDrift)
	}
	vector := make([]float32, dimensions)
	for i := range vector {
		vector[i] = math.Float32frombits(binary.LittleEndian.Uint32(encoded[i*4:]))
	}
	if err := ValidateVector(vector, dimensions); err != nil {
		return nil, err
	}
	return vector, nil
}
// ValidateVector checks a model response or previously stored vector before use.
func ValidateVector(vector []float32, dimensions int) error {
	if dimensions < 1 || dimensions > 4096 || len(vector) != dimensions {
		return failure(knowl.RetrievalDimensionMismatch)
	}
	squared := 0.0
	for _, value := range vector {
		v := float64(value)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return failure(knowl.RetrievalProjectionDrift)
		}
		squared += v * v
	}
	if math.Abs(squared-1) > 0.001 {
		return failure(knowl.RetrievalProjectionDrift)
	}
	return nil
}

package main

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"

	"github.com/streamer45/silero-vad-go/speech"
)

// newTestDetector loads a Silero detector the same way handleConnection does. The model
// must be in the working directory, as it must for the server itself.
func newTestDetector(t *testing.T) *speech.Detector {
	t.Helper()
	detector, err := newVADDetector()
	if err != nil {
		t.Fatalf("newVADDetector: %v", err)
	}
	t.Cleanup(func() {
		if err := destroyVADDetector(detector); err != nil {
			t.Errorf("destroy VAD detector: %v", err)
		}
	})
	return detector
}

// vadWindowCount is the number of VAD windows each detector scores in the detector test.
const vadWindowCount = 40

// loudWindows returns white noise at near full scale, which Silero scores as speech for
// the whole sequence, so each score depends on the RNN state carried from the windows
// before it.
func loudWindows() [][]float32 {
	random := rand.New(rand.NewSource(1))
	windows := make([][]float32, vadWindowCount)
	for i := range windows {
		window := make([]float32, vadFrameSize/2)
		for j := range window {
			window[j] = (random.Float32()*2 - 1) * 0.9
		}
		windows[i] = window
	}
	return windows
}

// silentWindows returns zero samples, which Silero scores as silence throughout.
func silentWindows() [][]float32 {
	windows := make([][]float32, vadWindowCount)
	for i := range windows {
		windows[i] = make([]float32, vadFrameSize/2)
	}
	return windows
}

// highest returns the largest score of a scored sequence.
func highest(scores []float32) float32 {
	result := scores[0]
	for _, score := range scores[1:] {
		if score > result {
			result = score
		}
	}
	return result
}

// scoreWindows runs windows through the pipeline's VAD path, one window after the other,
// and returns the score of each window.
func scoreWindows(pipeline *pipelineState, connection *connectionState, windows [][]float32) ([]float32, error) {
	scores := make([]float32, len(windows))
	for i, window := range windows {
		score, err := inferVADWithContext(pipeline, connection, window)
		if err != nil {
			return nil, fmt.Errorf("score window %d: %w", i, err)
		}
		scores[i] = score
	}
	return scores, nil
}

// TestVADDetectors_coexistAndInferConcurrently verifies what one detector per device
// connection relies on: several detectors exist at once in the process, and two of them
// scoring different audio from goroutines that run at the same time each get exactly the
// scores they produce when they are the only detector in use. Equal scores rule out one
// detector being affected by the other's RNN state.
func TestVADDetectors_coexistAndInferConcurrently(t *testing.T) {
	loud := loudWindows()
	silent := silentWindows()

	// scoreAlone creates its own detector for each call, so the concurrent pair below
	// exists in addition to detectors that are still being destroyed at the end of the
	// test.
	scoreAlone := func(windows [][]float32) []float32 {
		scores, err := scoreWindows(&pipelineState{}, &connectionState{detector: newTestDetector(t)}, windows)
		if err != nil {
			t.Fatalf("score windows one at a time: %v", err)
		}
		return scores
	}
	loudAlone := scoreAlone(loud)
	silentAlone := scoreAlone(silent)

	// The comparison only means something if the two inputs score differently.
	if highest(loudAlone) <= highest(silentAlone) {
		t.Fatalf("the test inputs do not score differently: highest loud score %f, highest silent score %f",
			highest(loudAlone), highest(silentAlone))
	}

	concurrent := []*connectionState{
		{detector: newTestDetector(t)},
		{detector: newTestDetector(t)},
	}
	sequences := [][][]float32{loud, silent}
	results := make([][]float32, len(concurrent))
	failure := make([]error, len(concurrent))
	var wait sync.WaitGroup
	start := make(chan struct{})
	for i, connection := range concurrent {
		wait.Add(1)
		go func() {
			defer wait.Done()
			// Both goroutines release together so their scoring overlaps in time.
			<-start
			results[i], failure[i] = scoreWindows(&pipelineState{}, connection, sequences[i])
		}()
	}
	close(start)
	wait.Wait()

	for i, name := range []string{"loud", "silent"} {
		if failure[i] != nil {
			t.Fatalf("%s sequence scored concurrently: %v", name, failure[i])
		}
		compareScores(t, name, results[i], [][]float32{loudAlone, silentAlone}[i])
	}
}

// compareScores fails the test when the concurrently produced scores differ from the
// scores of the same input scored one detector at a time. The tolerance absorbs floating
// point differences between runs, which shared state would exceed by a wide margin.
func compareScores(t *testing.T, name string, got []float32, want []float32) {
	t.Helper()
	for i := range want {
		difference := got[i] - want[i]
		if difference > 0 || difference < -0.0001 {
			t.Errorf("%s window %d: concurrent score %f, alone score %f", name, i, got[i], want[i])
		}
	}
}

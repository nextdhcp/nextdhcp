package probe

import (
	"testing"

	"github.com/nextdhcp/nextdhcp/plugin/test"
	"github.com/stretchr/testify/assert"
)

func TestProbePlugin(t *testing.T) {
	for input, disabled := range map[string]bool{
		"probe off":           true,
		"probe on":            false,
		"probe off\nprobe on": false,
	} {
		c := test.CreateTestBed(t, input)
		assert.NoError(t, setupProbe(c), input)
		assert.Equal(t, disabled, c.Server.DisableProbe, input)
	}

	for _, input := range []string{"probe", "probe no", "probe off 1s"} {
		err := setupProbe(test.CreateTestBed(t, input))
		assert.ErrorContains(t, err, "Testfile:1", input)
	}
}

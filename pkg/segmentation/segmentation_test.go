package segmentation_test

import (
	"testing"

	"github.com/grafana/k6-operator/pkg/segmentation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCommandFragments(t *testing.T) {
	output, err := segmentation.NewCommandFragments(1, 4)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"--execution-segment=0:1/4",
		"--execution-segment-sequence=0,1/4,2/4,3/4,1",
	}, output)
}

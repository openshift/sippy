package disruptionepisodes

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJSONColumnRoundTrip(t *testing.T) {
	const payload = `{"rows":[1,2],"unstructured":true}`
	var decoded jsonColumn[json.RawMessage]
	require.NoError(t, decoded.Scan([]byte(payload)))
	encoded, err := decoded.Value()
	require.NoError(t, err)
	assert.Equal(t, payload, encoded)
	assert.JSONEq(t, payload, string(decoded.Data))
	assert.Error(t, decoded.Scan([]byte(`not json`)))
	assert.Error(t, decoded.Scan(123))
}

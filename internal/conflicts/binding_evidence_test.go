package conflicts

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestBindingEvidenceDistinguishesInferredValues(t *testing.T) {
	x, y := uuid.New(), uuid.New()
	col := bindingCollision{Parameter: "cache.mode", Value: "online", OtherValue: "offline"}
	question, text := formatBindingCollisionText("writer", "reader", x, y, []bindingCollision{col})
	assert.Equal(t, "the value of cache.mode", question)
	assert.Contains(t, text, `writer set cache.mode to "online"`)
	assert.NotContains(t, text, "Both decisions are current")
	col.OtherProvenance = model.BindingProvenanceExtracted
	question, text = formatBindingCollisionText("writer", "reader", x, y, []bindingCollision{col})
	assert.Equal(t, "the value of cache.mode", question)
	assert.Contains(t, text, `writer: "online"`)
	assert.Contains(t, text, `inferred from reader: "offline"`)
	assert.NotContains(t, text, "inferred from writer")
	assert.NotContains(t, text, "set the same parameter")
	other := bindingCollision{Parameter: "cache.age", Value: "20", OtherValue: "15", Provenance: model.BindingProvenanceExtracted}
	question, text = formatBindingCollisionText("editor", "editor", x, y, []bindingCollision{col, other})
	assert.Equal(t, "the values of cache.mode, cache.age", question)
	assert.Contains(t, text, "inferred from editor ("+x.String()+`): "20"`)
	assert.Contains(t, text, "inferred from editor ("+y.String()+`): "offline"`)
	assert.Contains(t, text, x.String()+`): "online"`)
	assert.Contains(t, text, y.String()+`): "15"`)
}

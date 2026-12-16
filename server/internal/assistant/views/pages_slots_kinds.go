package views

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/jsonsubset"
	"github.com/nwverse/persona/server/internal/lazyre"
)

// The components a dashboard's bound routine may replace (#33627; docs/assistant/dashboards.md, "Choosing what a routine
// can refresh"), one closed shape per type: plain text, and the data-visualization components a page draws at UI version
// 10 with nothing to tap in them (metric with detail and spark, progress, stat_grid, chart, read-only table and graph).
// Each shape lists every field it allows, nested ones included, so actions, controls, links, icons, badges, images,
// HTML and bindings are absent by construction, and its tones leave out danger. The same shapes decide which stored
// components are slots at all (safeSlotFields) and what the routine may send in their place (pageSlotSchema), so a
// slot is always replaced by a component of the same closed shape.

// pageSlotDefs are the shapes' shared parts, the routine tool schema's $defs.
var pageSlotDefs = json.RawMessage(`{
	"key":{"type":"string","minLength":1,"maxLength":128,"pattern":"\\S"},
	"words":{"type":"string","minLength":1,"maxLength":2000,"pattern":"\\S"},
	"note":{"type":"string","maxLength":2000},
	"short":{"type":"string","maxLength":40},
	"tone":{"type":"string","enum":["neutral","positive","caution"]},
	"color":{"type":"string","enum":["red","orange","amber","yellow","green","teal","blue","indigo","purple","pink","gray"]},
	"spark":{"type":"object","additionalProperties":false,"required":["values"],"properties":{
		"values":{"type":"array","minItems":2,"maxItems":60,"items":{"type":"number"}},
		"tone":{"$ref":"#/$defs/tone"},"color":{"$ref":"#/$defs/color"},"fill":{"type":"boolean"}}},
	"stat":{"type":"object","additionalProperties":false,"required":["label","value"],"properties":{
		"label":{"$ref":"#/$defs/words"},"value":{"$ref":"#/$defs/words"},"detail":{"$ref":"#/$defs/note"},
		"tone":{"$ref":"#/$defs/tone"},"spark":{"$ref":"#/$defs/spark"}}},
	"series":{"type":"object","additionalProperties":false,"required":["points"],"properties":{
		"name":{"$ref":"#/$defs/short"},"tone":{"$ref":"#/$defs/tone"},"color":{"$ref":"#/$defs/color"},
		"points":{"type":"array","minItems":1,"maxItems":240,"items":{"type":"object","additionalProperties":false,"required":["label","value"],"properties":{
			"label":{"$ref":"#/$defs/short"},"value":{"type":"number"},"display":{"$ref":"#/$defs/short"}}}}}},
	"column":{"type":"object","additionalProperties":false,"required":["title"],"properties":{
		"title":{"type":"string","maxLength":200},"align":{"type":"string","enum":["start","end"]}}},
	"node":{"type":"object","additionalProperties":false,"required":["id","title"],"properties":{
		"id":{"$ref":"#/$defs/key"},"title":{"type":"string","minLength":1,"maxLength":200},"subtitle":{"type":"string","maxLength":200},
		"tone":{"$ref":"#/$defs/tone"},"color":{"$ref":"#/$defs/color"},"progress":{"type":"number","minimum":0,"maximum":1},
		"group":{"type":"string","minLength":1,"maxLength":60},"started_at":{"type":"number","minimum":0},"ended_at":{"type":"number","minimum":0},
		"detail":{"$ref":"#/$defs/note"},
		"facts":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["value"],"properties":{
			"label":{"type":"string","maxLength":200},"value":{"type":"string","minLength":1,"maxLength":2000}}}}}},
	"edge":{"type":"object","additionalProperties":false,"required":["from","to"],"properties":{"from":{"$ref":"#/$defs/key"},"to":{"$ref":"#/$defs/key"}}}
}`)

// pageSlotItems is one replaceable component: exactly one of the closed shapes, told apart by type.
var pageSlotItems = json.RawMessage(`{"oneOf":[
	{"type":"object","additionalProperties":false,"required":["type","key","text"],"properties":{"type":{"const":"text"},"key":{"$ref":"#/$defs/key"},"text":{"$ref":"#/$defs/words"}}},
	{"type":"object","additionalProperties":false,"required":["type","key","label","value"],"properties":{"type":{"const":"metric"},"key":{"$ref":"#/$defs/key"},
		"label":{"$ref":"#/$defs/words"},"value":{"$ref":"#/$defs/words"},"detail":{"$ref":"#/$defs/note"},"tone":{"$ref":"#/$defs/tone"},"spark":{"$ref":"#/$defs/spark"}}},
	{"type":"object","additionalProperties":false,"required":["type","key","label","ratio"],"properties":{"type":{"const":"progress"},"key":{"$ref":"#/$defs/key"},
		"label":{"$ref":"#/$defs/words"},"ratio":{"type":"number","minimum":0,"maximum":1},"detail":{"$ref":"#/$defs/note"},"tone":{"$ref":"#/$defs/tone"},
		"style":{"type":"string","enum":["bar","ring"]}}},
	{"type":"object","additionalProperties":false,"required":["type","key","stats"],"properties":{"type":{"const":"stat_grid"},"key":{"$ref":"#/$defs/key"},
		"stats":{"type":"array","minItems":1,"maxItems":6,"items":{"$ref":"#/$defs/stat"}}}},
	{"type":"object","additionalProperties":false,"required":["type","key","kind","series"],"properties":{"type":{"const":"chart"},"key":{"$ref":"#/$defs/key"},
		"kind":{"type":"string","enum":["line","bar","area","pie","donut"]},"series":{"type":"array","minItems":1,"maxItems":4,"items":{"$ref":"#/$defs/series"}},
		"title":{"$ref":"#/$defs/note"},"unit":{"$ref":"#/$defs/note"},"stacked":{"type":"boolean"},"detail":{"$ref":"#/$defs/note"},"center":{"type":"string","maxLength":20}}},
	{"type":"object","additionalProperties":false,"required":["type","key","columns","rows"],"properties":{"type":{"const":"table"},"key":{"$ref":"#/$defs/key"},
		"columns":{"type":"array","minItems":1,"maxItems":8,"items":{"$ref":"#/$defs/column"}},
		"rows":{"type":"array","maxItems":100,"items":{"type":"array","maxItems":8,"items":{"type":"string","maxLength":2000}}},"caption":{"$ref":"#/$defs/note"}}},
	{"type":"object","additionalProperties":false,"required":["type","key","nodes"],"properties":{"type":{"const":"graph"},"key":{"$ref":"#/$defs/key"},
		"nodes":{"type":"array","minItems":1,"maxItems":300,"items":{"$ref":"#/$defs/node"}},"edges":{"type":"array","maxItems":600,"items":{"$ref":"#/$defs/edge"}},
		"layout":{"type":"string","enum":["tree","layered"]},"direction":{"type":"string","enum":["right","down"]},
		"selected":{"type":"string","maxLength":128},"folded":{"type":"array","maxItems":300,"items":{"$ref":"#/$defs/key"}}}}
]}`)

// pageSlotItemSchema is pageSlotItems compiled on its own, with the shared parts at its root as in the tool schema.
var pageSlotItemSchema = sync.OnceValue(func() map[string]any {
	schema, err := jsonsubset.Compile(json.RawMessage(`{"$defs":` + string(pageSlotDefs) + `,"allOf":[` + string(pageSlotItems) + `]}`))
	if err != nil {
		panic("page slot schema: " + err.Error())
	}
	return schema
})

// slotMarkup is the start of an HTML or XML tag (`<a`, `</`, `<!`, `<?`): page text is drawn as text, and a slot's
// words never look like markup either.
var slotMarkup = lazyre.New(`<[A-Za-z!/?]`)

// slotPlainWords says whether every string in value, at any depth, is plain words: no link or Markdown link target
// (`://`, `](`) and nothing that reads as markup.
func slotPlainWords(value any) bool {
	switch data := value.(type) {
	case string:
		return !strings.Contains(data, "://") && !strings.Contains(data, "](") && !slotMarkup.MatchString(data)
	case map[string]any:
		for _, child := range data {
			if !slotPlainWords(child) {
				return false
			}
		}
	case []any:
		for _, child := range data {
			if !slotPlainWords(child) {
				return false
			}
		}
	}
	return true
}

// safeSlotFields says whether item, decoded with its numbers as json.Number (jsonsubset.Decode), is a component a
// bound routine may replace: one of the closed shapes, in plain words.
func safeSlotFields(item map[string]any) bool {
	return jsonsubset.Validate(pageSlotItemSchema(), item) == "" && slotPlainWords(item)
}

package transcribe

import (
	"testing"
	"time"
)

func TestLlamaResponse(t *testing.T) {
	const text = "No, I do not open the gate."
	const duration = time.Second
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"plain", `{"text":"No, I do not open the gate."}`, true},
		{"completion", `{"type":"transcript.text.done","text":"No, I do not open the gate.","usage":{"type":"tokens","input_tokens":52,"output_tokens":13,"total_tokens":65,"input_tokens_details":{"cached_tokens":0}}}`, true},
		{"type only", `{"text":"No, I do not open the gate.","type":"transcript.text.done"}`, true},
		{"usage only", `{"text":"No, I do not open the gate.","usage":{}}`, true},
		{"wrong type", `{"text":"hello","type":"transcript.text.delta"}`, false},
		{"numeric type", `{"text":"hello","type":1}`, false},
		{"null type", `{"text":"hello","type":null}`, false},
		{"null usage", `{"text":"hello","usage":null}`, false},
		{"array usage", `{"text":"hello","usage":[]}`, false},
		{"string usage", `{"text":"hello","usage":"tokens"}`, false},
		{"extra key", `{"text":"hello","type":"transcript.text.done","usage":{},"segments":[]}`, false},
		{"error", `{"text":"hello","error":{"message":"failed"}}`, false},
		{"null error", `{"text":"hello","error":null}`, false},
		{"missing text", `{"type":"transcript.text.done","usage":{}}`, false},
		{"null text", `{"text":null}`, false},
		{"numeric text", `{"text":1}`, false},
		{"null reply", `null`, false},
		{"trailing JSON", `{"text":"hello"} {}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, evidence, err := localASRSegments([]byte(tc.body), duration, "Original")
			if !tc.valid {
				if err == nil || len(got) != 0 {
					t.Fatalf("expected rejection, got %+v, err=%v", got, err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].Start != 0 || got[0].End != duration || got[0].Speaker != "Original" || got[0].Text != text || evidence.Primary != text || evidence.ReviewReason != "" {
				t.Fatalf("unexpected response: %+v, evidence=%+v, err=%v", got, evidence, err)
			}
		})
	}
}

func TestLlamaResponseGlossaryEcho(t *testing.T) {
	const glossary = "Rowan, Riverford"
	if !glossaryEcho("Rowan, Riverford.", glossary) {
		t.Fatal("expected glossary list to be detected")
	}
	if glossaryEcho("Rowan, we should go to Riverford.", glossary) {
		t.Fatal("natural speech containing glossary names was detected as an echo")
	}
}

package contracts

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const registryDoc = "../docs/home-native/contracts.md"

func mustLookup(t *testing.T, id string) *Contract {
	t.Helper()
	contract, err := Lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	return contract
}

// The registry table in contracts.md lists exactly the hn contracts that have
// files, with the same summaries.
func TestRegistryTableMatchesTheFiles(t *testing.T) {
	all, err := All()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(registryDoc)
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile("(?m)^\\| \\[`(hn\\.[^`]+)`\\]\\([^)]*\\) \\| (.+?) \\|$")
	listed := map[string]string{}
	for _, match := range row.FindAllStringSubmatch(string(doc), -1) {
		listed[match[1]] = match[2]
	}
	for _, contract := range all {
		summary, ok := listed[contract.ID]
		if !ok {
			t.Errorf("%s has a file but is not in the registry table", contract.ID)
		} else if summary != contract.Summary {
			t.Errorf("%s: the table says %q, the file %q", contract.ID, summary, contract.Summary)
		}
		delete(listed, contract.ID)
	}
	for id := range listed {
		t.Errorf("%s is in the registry table but has no file", id)
	}
}

// Every JSON example in a contract's section of contracts.md is a valid
// response item.
func TestRegistryExamplesAreValidItems(t *testing.T) {
	doc, err := os.ReadFile(registryDoc)
	if err != nil {
		t.Fatal(err)
	}
	sections := regexp.MustCompile("(?m)^#{2,3} ").Split(string(doc), -1)
	example := regexp.MustCompile("(?s)```json\n(.*?)```")
	all, err := All()
	if err != nil {
		t.Fatal(err)
	}
	for _, contract := range all {
		var section string
		for _, candidate := range sections {
			if strings.HasPrefix(candidate, "`"+contract.ID+"`\n") {
				section = candidate
			}
		}
		examples := example.FindAllStringSubmatch(section, -1)
		if len(examples) == 0 {
			t.Errorf("%s: no JSON example in contracts.md", contract.ID)
		}
		for _, match := range examples {
			if err := contract.ValidateItem([]byte(match[1])); err != nil {
				t.Errorf("%s: example %s: %v", contract.ID, strings.TrimSpace(match[1]), err)
			}
		}
	}
}

func TestParams(t *testing.T) {
	classify := mustLookup(t, "hn.classify.image/1")
	for _, params := range []string{"", " ", "{}", `{"top_k": 1}`, `{"top_k": 100}`} {
		if err := classify.ValidateParams(params); err != nil {
			t.Errorf("%q: %v", params, err)
		}
	}
	for _, params := range []string{`{"top_k": 0}`, `{"top_k": 101}`, `{"top_k": "3"}`, `{"top_k": 2.5}`, `{"k": 3}`, `[]`, `{`} {
		if classify.ValidateParams(params) == nil {
			t.Errorf("%q was accepted", params)
		}
	}
	if mustLookup(t, "hn.ocr/1").ValidateParams(`{"top_k": 3}`) == nil {
		t.Error("hn.ocr/1 accepted top_k")
	}
}

func TestAttributes(t *testing.T) {
	ocr := mustLookup(t, "hn.ocr/1")
	if err := ocr.ValidateAttributes(map[string]string{"ocr.languages": "zh,en,pt-BR"}); err != nil {
		t.Error(err)
	}
	for _, attributes := range []map[string]string{
		{},
		{"ocr.languages": ""},
		{"ocr.languages": "zh, en"},
		{"ocr.languages": "zh", "embedding.dim": "4"},
	} {
		if ocr.ValidateAttributes(attributes) == nil {
			t.Errorf("%v was accepted", attributes)
		}
	}
	image := mustLookup(t, "hn.embed.image/1")
	if err := image.ValidateAttributes(map[string]string{"embedding.space": "s/v1", "embedding.dim": "768"}); err != nil {
		t.Errorf("optional image.scores: %v", err)
	}
	if image.ValidateAttributes(map[string]string{"embedding.space": "s/v1", "embedding.dim": "0768"}) == nil {
		t.Error("embedding.dim 0768 was accepted")
	}
}

func TestCommonAttributes(t *testing.T) {
	for _, id := range []string{"hn.ocr/1", "hn.embed.text/1", "hn.face.recognize/1"} {
		contract := mustLookup(t, id)
		required := map[string]string{"ocr.languages": "en", "embedding.space": "s/v1", "embedding.dim": "8"}
		attributes := map[string]string{}
		for key := range contract.Attributes {
			attributes[key] = required[key]
		}
		for _, device := range []string{"gpu", "cpu"} {
			attributes["exec.device"] = device
			if err := contract.ValidateAttributes(attributes); err != nil {
				t.Errorf("%s exec.device=%s: %v", id, device, err)
			}
		}
		for _, device := range []string{"", "GPU", "metal", "npu"} {
			attributes["exec.device"] = device
			if contract.ValidateAttributes(attributes) == nil {
				t.Errorf("%s exec.device=%q was accepted", id, device)
			}
		}
	}
}

func TestItemsRejectDrift(t *testing.T) {
	ocr := mustLookup(t, "hn.ocr/1")
	for _, item := range []string{
		`{"regions": [{"text": "EXIT", "confidence": 0.9, "points": [[0,0],[1,0],[1,1],[0,1]]}]}`,
		`{"regions": [{"text": "EXIT", "confidence": 0.9, "polygon": [[0,0],[1,0],[1,1]]}]}`,
		`{"regions": [{"text": "EXIT", "confidence": 1.5, "polygon": [[0,0],[1,0],[1,1],[0,1]]}]}`,
		`{"regions": [], "language": "en"}`,
	} {
		if ocr.ValidateItem([]byte(item)) == nil {
			t.Errorf("accepted %s", item)
		}
	}
	if _, err := Lookup("hn.ocr/2"); err == nil {
		t.Error("hn.ocr/2 was found")
	}
}

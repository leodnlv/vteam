package output

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/model"
)

type contract struct {
	name        string
	schema      obj
	interactive bool
	// notOffered are AgentOutput fields this schema leaves out on purpose.
	notOffered []string
	// onlySchemaRequires are fields the validator accepts as missing although the schema requires them.
	onlySchemaRequires []string
}

func contracts(t *testing.T) []contract {
	tasks := parseSchema(t, SchemaOptions{TaskContent: true, Memory: true, ThreadReplies: true})
	content := props(props(tasks)["content"].(obj))
	content["type"].(obj)["enum"] = []any{"tasks"}
	content["body"] = obj{"type": "array", "items": content["body"], "minItems": 1.0}

	return []contract{
		{name: "generic", schema: parseSchema(t, SchemaOptions{Memory: true, ThreadReplies: true})},
		{name: "task", schema: parseSchema(t, SchemaOptions{TaskContent: true, Memory: true, ThreadReplies: true})},
		{name: "tasks", schema: tasks, interactive: true},
		{name: "review", schema: parseSchema(t, SchemaOptions{ReviewContent: true, Approve: true, Memory: true, ThreadReplies: true}),
			notOffered: []string{"filesChanged", "commitMessage"}, onlySchemaRequires: []string{"content.body.approve"}},
	}
}

// checkSchema covers the JSON Schema keywords Schema uses and panics on any other, so a new one cannot go unchecked.
func checkSchema(schema obj, v any) error {
	for keyword := range schema {
		if !slices.Contains([]string{"type", "enum", "minLength", "minItems", "minimum", "items", "properties", "required", "additionalProperties"}, keyword) {
			panic("checkSchema does not support " + keyword)
		}
	}
	atLeast := func(keyword string, n float64) error {
		if limit, ok := schema[keyword].(float64); ok && n < limit {
			return fmt.Errorf("%v is below %s", v, keyword)
		}
		return nil
	}
	wrongType := fmt.Errorf("%v is not of type %v", v, schema["type"])
	switch schema["type"] {
	case "string":
		s, ok := v.(string)
		if !ok {
			return wrongType
		}
		if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, v) {
			return fmt.Errorf("%q is not in %v", s, enum)
		}
		return atLeast("minLength", float64(len(s)))
	case "integer":
		n, ok := v.(float64)
		if !ok || n != math.Trunc(n) {
			return wrongType
		}
		return atLeast("minimum", n)
	case "boolean":
		if _, ok := v.(bool); !ok {
			return wrongType
		}
		return nil
	case "array":
		items, ok := v.([]any)
		if !ok {
			return wrongType
		}
		for _, item := range items {
			if err := checkSchema(schema["items"].(obj), item); err != nil {
				return err
			}
		}
		return atLeast("minItems", float64(len(items)))
	case "object":
		o, ok := v.(obj)
		if !ok {
			return wrongType
		}
		for _, key := range schema["required"].([]any) {
			if _, ok := o[key.(string)]; !ok {
				return fmt.Errorf("%v is missing", key)
			}
		}
		for key, value := range o {
			property, ok := props(schema)[key]
			if !ok {
				return fmt.Errorf("%s is unknown", key)
			}
			if err := checkSchema(property.(obj), value); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
		return nil
	}
	panic(fmt.Sprintf("checkSchema does not support type %v", schema["type"]))
}

// fullDocument returns a document with every field the schema offers, none of them a zero value.
func fullDocument(schema obj) any {
	switch schema["type"] {
	case "string":
		if enum, ok := schema["enum"].([]any); ok {
			return enum[0]
		}
		return "text"
	case "integer":
		return 1.0
	case "boolean":
		return true
	case "array":
		return []any{fullDocument(schema["items"].(obj))}
	case "object":
		doc := obj{}
		for key, property := range props(schema) {
			doc[key] = fullDocument(property.(obj))
		}
		return doc
	}
	panic(fmt.Sprintf("fullDocument does not support type %v", schema["type"]))
}

// eachVariant changes one place of the document at a time and calls visit while the change is in place. A removed
// field is reported with removed set.
func eachVariant(schema obj, value any, path string, set func(any), visit func(path string, removed bool, value any)) {
	probes := []any{nil, "", "text", 0.0, 1.0, 1.5, true, []any{}, []any{nil}, obj{}}
	if enum, ok := schema["enum"].([]any); ok {
		probes = append(probes, enum...)
	}
	for _, probe := range probes {
		set(probe)
		visit(path, false, probe)
	}
	set(value)

	switch value := value.(type) {
	case []any:
		eachVariant(schema["items"].(obj), value[0], path+"[0]", func(v any) { value[0] = v }, visit)
	case obj:
		for key, property := range props(schema) {
			fieldPath := strings.TrimPrefix(path+"."+key, ".")
			field := value[key]
			delete(value, key)
			visit(fieldPath, true, nil)
			value[key] = field
			eachVariant(property.(obj), field, fieldPath, func(v any) { value[key] = v }, visit)
		}
	}
}

func TestSchemaAndValidatorAgree(t *testing.T) {
	for _, c := range contracts(t) {
		t.Run(c.name, func(t *testing.T) {
			doc := fullDocument(c.schema)
			if err := checkSchema(c.schema, doc); err != nil {
				t.Fatalf("the schema rejects the full document: %v", err)
			}
			if err := validate(doc, c.interactive); err != nil {
				t.Fatalf("the validator rejects the full document: %v", err)
			}
			eachVariant(c.schema, doc, "", func(v any) { doc = v }, func(path string, removed bool, value any) {
				change := fmt.Sprintf("%s = %#v", path, value)
				if removed {
					change = path + " removed"
				}
				schemaErr, validatorErr := checkSchema(c.schema, doc), validate(doc, c.interactive)
				if removed && slices.Contains(c.onlySchemaRequires, path) {
					if schemaErr == nil || validatorErr != nil {
						t.Errorf("%s: expected only the schema to reject it; schema: %v, validator: %v", change, schemaErr, validatorErr)
					}
					return
				}
				if (schemaErr == nil) != (validatorErr == nil) {
					t.Errorf("%s: schema: %v, validator: %v", change, schemaErr, validatorErr)
				}
			})
		})
	}
}

func TestAgentOutputKeepsEverySchemaField(t *testing.T) {
	for _, c := range contracts(t) {
		t.Run(c.name, func(t *testing.T) {
			want := fullDocument(c.schema)
			out, err := parse(mustJSON(want), c.interactive)
			if err != nil {
				t.Fatal(err)
			}
			var got any
			if err := json.Unmarshal([]byte(mustJSON(out)), &got); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("(-schema +struct):\n%s", diff)
			}
		})
	}
}

func contentBodyTypes() map[string]reflect.Type {
	bodies := map[string]reflect.Type{}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[model.Content]()) {
		if f.Name != "Type" {
			bodies[strings.ToLower(f.Name)] = f.Type
		}
	}
	return bodies
}

// structFields lists the JSON paths of typ, with the content body being of type body.
func structFields(typ, body reflect.Type, path string) []string {
	switch {
	case typ == reflect.TypeFor[model.Content]():
		return append([]string{path + ".type", path + ".body"}, structFields(body, body, path+".body")...)
	case typ.Kind() == reflect.Pointer:
		return structFields(typ.Elem(), body, path)
	case typ.Kind() == reflect.Slice:
		return structFields(typ.Elem(), body, path+"[]")
	case typ.Kind() != reflect.Struct:
		return nil
	}
	var fields []string
	for _, f := range reflect.VisibleFields(typ) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		fieldPath := strings.TrimPrefix(path+"."+name, ".")
		fields = append(append(fields, fieldPath), structFields(f.Type, body, fieldPath)...)
	}
	return fields
}

func schemaFields(schema obj, path string) []string {
	if items, ok := schema["items"].(obj); ok {
		return schemaFields(items, path+"[]")
	}
	if schema["type"] != "object" {
		return nil
	}
	var fields []string
	for key, property := range props(schema) {
		fieldPath := strings.TrimPrefix(path+"."+key, ".")
		fields = append(append(fields, fieldPath), schemaFields(property.(obj), fieldPath)...)
	}
	return fields
}

func TestSchemaOffersEveryAgentOutputField(t *testing.T) {
	bodies := contentBodyTypes()
	for _, c := range contracts(t) {
		t.Run(c.name, func(t *testing.T) {
			body, ok := bodies[c.name]
			if !ok {
				t.Fatalf("model.Content has no field for %q", c.name)
			}
			want := slices.DeleteFunc(structFields(reflect.TypeFor[model.AgentOutput](), body, ""), func(path string) bool {
				top, _, _ := strings.Cut(path, ".")
				return slices.Contains(c.notOffered, top)
			})
			got := schemaFields(c.schema, "")
			slices.Sort(want)
			slices.Sort(got)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("(-struct +schema):\n%s", diff)
			}
		})
		delete(bodies, c.name)
	}
	if len(bodies) > 0 {
		t.Errorf("content types without a contract: %v", slices.Collect(maps.Keys(bodies)))
	}
}

// The validator ignores unknown keys, so the names of the fields it reads are taken from its source.
func validatorKeys(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "output.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	accessors := map[string]bool{}
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv != nil {
			accessors[fn.Name.Name] = true
		}
	}
	keys := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		method, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !accessors[method.Sel.Name] {
			return true
		}
		if key, ok := call.Args[0].(*ast.BasicLit); ok && key.Kind == token.STRING {
			name, _ := strconv.Unquote(key.Value)
			keys[name] = true
		}
		return true
	})
	return slices.Sorted(maps.Keys(keys))
}

func eachObject(schema obj, value any, path string, visit func(path string, schema, object obj)) {
	switch value := value.(type) {
	case []any:
		eachObject(schema["items"].(obj), value[0], path+"[0]", visit)
	case obj:
		visit(path, schema, value)
		for key, property := range props(schema) {
			eachObject(property.(obj), value[key], strings.TrimPrefix(path+"."+key, "."), visit)
		}
	}
}

// The validator rejects null for every key it reads, so a null it accepts is a key it does not read at that place.
func TestValidatorReadsOnlyFieldsTheSchemaOffers(t *testing.T) {
	keys := validatorKeys(t)
	if len(keys) == 0 {
		t.Fatal("found no fields in the validator")
	}
	for _, c := range contracts(t) {
		t.Run(c.name, func(t *testing.T) {
			doc := fullDocument(c.schema)
			eachObject(c.schema, doc, "", func(path string, schema, object obj) {
				for _, key := range keys {
					if _, offered := props(schema)[key]; offered || path == "" && slices.Contains(c.notOffered, key) {
						continue
					}
					object[key] = nil
					if err := validate(doc, c.interactive); err != nil {
						t.Errorf("the validator reads a field the schema does not offer there: %v", err)
					}
					delete(object, key)
				}
			})
		})
	}
}

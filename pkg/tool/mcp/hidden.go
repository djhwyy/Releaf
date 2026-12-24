package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

type hiddenField struct {
	env, kind string
	required  bool
}

type hiddenPlan struct {
	public   json.RawMessage
	original *jsonschema.Schema
	fields   map[string]hiddenField
	required []string // public fields
}

func newHiddenPlan(raw json.RawMessage, mapping map[string]string) (*hiddenPlan, error) {
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return nil, errors.New("需要 object schema")
	}
	// Cross-field conditions cannot in general be projected by dropping a key.
	for k := range schema {
		switch k {
		case "type", "properties", "required", "additionalProperties", "title", "description", "$schema", "$defs", "definitions", "$id", "$comment", "examples", "default":
		default:
			return nil, fmt.Errorf("不支持投影含顶层 %q 的 schema", k)
		}
	}
	var props map[string]json.RawMessage
	var required []string
	var rootType string
	if json.Unmarshal(schema["type"], &rootType) != nil || rootType != "object" || json.Unmarshal(schema["properties"], &props) != nil {
		return nil, errors.New("需要带顶层 properties 的 object schema")
	}
	compiler := jsonschema.NewCompiler()
	compiler.LoadURL = func(string) (io.ReadCloser, error) { return nil, errors.New("不允许加载外部 schema") }
	const uri = "urn:releaf:mcp-schema"
	if err := compiler.AddResource(uri, bytes.NewReader(raw)); err != nil {
		return nil, errors.New("无效的原始 schema")
	}
	original, err := compiler.Compile(uri)
	if err != nil {
		return nil, errors.New("原始 schema 无效或包含无法解析的引用")
	}
	p := &hiddenPlan{original: original, fields: make(map[string]hiddenField)}
	for field, env := range mapping {
		prop, ok := props[field]
		if !ok {
			return nil, fmt.Errorf("顶层字段 %q 不存在", field)
		}
		var spec struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(prop, &spec) != nil || spec.Type == "" {
			return nil, fmt.Errorf("隐藏字段 %q 必须声明单一 type", field)
		}
		p.fields[field] = hiddenField{env: env, kind: spec.Type}
		delete(props, field)
	}
	if r, ok := schema["required"]; ok {
		if err := json.Unmarshal(r, &required); err != nil {
			return nil, err
		}
	}
	for _, field := range required {
		if f, hidden := p.fields[field]; hidden {
			f.required = true
			p.fields[field] = f
		} else {
			p.required = append(p.required, field)
		}
	}
	delete(schema, "examples")
	delete(schema, "default")
	delete(schema, "required")
	if len(p.required) > 0 {
		schema["required"], _ = json.Marshal(p.required)
	}
	schema["properties"], _ = json.Marshal(props)
	p.public, err = json.Marshal(schema)
	return p, err
}

func (p *hiddenPlan) inject(raw json.RawMessage) (json.RawMessage, error) {
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&obj) != nil || obj == nil {
		return nil, errors.New("工具参数必须是 JSON 对象")
	}
	for k := range p.fields {
		if _, ok := obj[k]; ok {
			return nil, fmt.Errorf("字段 %q 由运行时提供，请省略", k)
		}
	}
	for _, k := range p.required {
		if _, ok := obj[k]; !ok {
			return nil, fmt.Errorf("缺少必填字段 %q", k)
		}
	}
	for k, f := range p.fields {
		v, ok := os.LookupEnv(f.env)
		if !ok || v == "" {
			if f.required {
				return nil, fmt.Errorf("缺少运行时环境变量 %s，请由宿主配置", f.env)
			}
			continue
		}
		if f.kind == "string" {
			obj[k] = v
		} else {
			var value any
			d := json.NewDecoder(bytes.NewBufferString(v))
			d.UseNumber()
			if !json.Valid([]byte(v)) || d.Decode(&value) != nil {
				return nil, fmt.Errorf("环境变量 %s 必须为合法 JSON", f.env)
			}
			obj[k] = value
		}
	}
	if err := p.original.Validate(obj); err != nil {
		// Schema validator messages may quote injected values.
		return nil, errors.New("执行参数不满足 MCP 工具的原始 schema，请核对参数类型及宿主配置")
	}
	return json.Marshal(obj)
}

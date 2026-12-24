package tool

import "encoding/json"

// ObjectSchema 构造 JSON Schema 的 object 定义。
func ObjectSchema(properties map[string]any, required ...string) json.RawMessage {
	if properties == nil {
		properties = map[string]any{}
	}
	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	data, _ := json.Marshal(schema)
	return data
}

// StringProp 构造 string 类型的属性定义。
func StringProp(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

// StringEnumProp 构造带枚举值的 string 属性定义。
func StringEnumProp(description string, values ...string) map[string]any {
	return map[string]any{
		"type":        "string",
		"description": description,
		"enum":        values,
	}
}

// IntProp 构造 integer 类型的属性定义。
func IntProp(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

// BoolProp 构造 boolean 类型的属性定义。
func BoolProp(description string) map[string]any {
	return map[string]any{"type": "boolean", "description": description}
}

// ArrayProp 构造 array 类型的属性定义。
func ArrayProp(description, itemType string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": description,
		"items":       map[string]any{"type": itemType},
	}
}

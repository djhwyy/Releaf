package tool

import (
	"context"
	"encoding/json"
	"testing"
)

func cloneTestTool(name string) Tool {
	spec := Spec{Name: name, Description: name, Parameters: ObjectSchema(map[string]any{})}
	return NewFuncTool(spec, func(ctx context.Context, args json.RawMessage) (Result, error) {
		return TextResult(name), nil
	})
}

func TestCloneFilteredAndHas(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(cloneTestTool("visible")); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterDeferred(cloneTestTool("deferred")); err != nil {
		t.Fatal(err)
	}
	if !reg.Has("visible") || !reg.Has("deferred") || reg.Has("missing") {
		t.Fatal("Has 判断错误")
	}

	clone := reg.CloneFiltered(func(name string, _ Spec) bool { return name != "visible" })
	if clone.Has("visible") || !clone.Has("deferred") {
		t.Fatal("CloneFiltered 过滤结果错误")
	}
	// clone 加载 deferred 不应影响原注册表
	if loaded, unknown := clone.LoadDeferred([]string{"deferred"}); len(loaded) != 1 || len(unknown) != 0 {
		t.Fatalf("clone LoadDeferred = %v / %v", loaded, unknown)
	}
	if res := clone.Execute(context.Background(), "deferred", nil); res.IsError || res.Content != "deferred" {
		t.Fatalf("clone execute = %+v", res)
	}
	if res := reg.Execute(context.Background(), "deferred", nil); !res.IsError {
		t.Fatalf("原注册表的 deferred 工具不应被 clone 加载: %+v", res)
	}
}

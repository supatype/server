package platformmcp

import (
	"slices"
	"testing"
)

// Every tool group adds its own advice and the admission's is shared, so a code could be defined in two
// places and the agent told one thing or the other by the order they were merged in.
func TestDeployAdviceIsDefinedOnceAcrossTheGroups(t *testing.T) {
	parts := adviceParts()
	defined := 0
	for _, part := range parts {
		defined += len(part)
	}
	merged, err := mergeAdvice(parts...)
	if err != nil {
		t.Fatalf("the groups' advice does not merge: %v", err)
	}
	if len(merged) != defined {
		t.Fatalf("the groups define %d codes and the merge holds %d", defined, len(merged))
	}
	if len(deployAdvice) != len(merged) {
		t.Fatalf("deployAdvice holds %d codes, the groups' merge %d", len(deployAdvice), len(merged))
	}
}

func TestMergeAdviceRefusesACodeDefinedTwice(t *testing.T) {
	_, err := mergeAdvice(map[string]string{"base_moved": "one"}, map[string]string{"retry": "x", "base_moved": "two"})
	if err == nil {
		t.Fatal("a code defined in two maps was merged")
	}
}

func namesOf(tools []deployTool) []string {
	var names []string
	for _, tool := range tools {
		names = append(names, tool.name)
	}
	return names
}

func TestDeployToolsAreListedGroupByGroup(t *testing.T) {
	without := []string{
		"get_schema_source", "list_migrations", "plan_schema_change", "apply_schema_plan", "rollback_schema",
		"get_function_source", "list_function_versions", "deploy_functions", "rollback_functions",
		"get_deploy_plan", "list_deploy_plans",
		"stage_site_files", "publish_site", "rollback_site",
		"stage_site_source", "rebuild_site", "get_site_source", "list_site_builds", "get_site_build", "apply_site_source_plan",
		"create_preview_environment",
		"get_project_settings", "update_project_setting",
		"create_project", "allow_origins",
	}
	if names := namesOf(deployTools(deployGroups(false))); !slices.Equal(names, without) {
		t.Fatalf("without the builder the tools are listed as %v, want %v", names, without)
	}
	want := append(without,
		"start_build", "list_files", "read_file", "search_files", "write_file", "edit_file", "start_check", "get_check", "get_preview_logs", "checkpoint", "plan_publish",
		"set_schedules", "set_rebuild_target", "set_studio_settings",
		"list_capabilities", "get_recipe", "search_docs", "request_capability",
	)
	if names := namesOf(deployTools(deployGroups(true))); !slices.Equal(names, want) {
		t.Fatalf("the tools are listed as %v, want %v", names, want)
	}
}

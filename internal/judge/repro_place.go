package judge

import "github.com/karimzakzouk/sentinel/internal/reprobuild"

// ResolveReproTestPath delegates to reprobuild so placement rules live in one package
// that both the judge and the fix agent can import without a cycle.
func ResolveReproTestPath(repoDir, reproPath, content string) string {
	return reprobuild.ResolveReproTestPath(repoDir, reproPath, content)
}

// ResolveReproTestPathWithTests delegates to reprobuild.
func ResolveReproTestPathWithTests(repoDir, reproPath, content string, existingTests []string) string {
	return reprobuild.ResolveReproTestPathWithTests(repoDir, reproPath, content, existingTests)
}

// RegisterReproInBuildConfig delegates to reprobuild.
func RegisterReproInBuildConfig(wsDir, reproRelPath string) (string, []byte, bool) {
	return reprobuild.RegisterReproInBuildConfig(wsDir, reproRelPath)
}

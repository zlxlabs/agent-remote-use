package ego

// taskSpaceGuardJS shadows the ego host taskSpace for Agent run_script stdin.
// Legal Agent scripts call taskSpace(aru.space); a different name is rejected
// rather than rewritten. Close/cleanup scripts do not use this prefix.
const taskSpaceGuardJS = "" +
	"const __aruOrigTaskSpace = taskSpace;\n" +
	"function __aruGuardedTaskSpace(name, ...rest) {\n" +
	"  if (name !== aru.space) {\n" +
	"    throw new Error(\"taskSpace name must be aru.space; use taskSpace(aru.space)\");\n" +
	"  }\n" +
	"  return __aruOrigTaskSpace(name, ...rest);\n" +
	"}\n" +
	"taskSpace = __aruGuardedTaskSpace;\n"

func wrapRunScript(aruJSON, script string) string {
	return "const aru = Object.freeze(" + aruJSON + ");\n" + taskSpaceGuardJS + script
}

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.LinkedHashMap;
import java.util.List;
import org.sonar.go.converter.GoConverter;
import org.sonar.go.plugin.CyclomaticComplexityVisitor;
import org.sonar.plugins.go.api.FunctionDeclarationTree;

// Scores Go files with the cyclomatic visitor of Sonar's Go analyzer. F rows
// hold the per-file columns of the peer ranking's receipts and N rows hold
// each function node. See README.md for how to run it.
class SonarCyclomaticFunctions {
    public static void main(String[] args) throws Exception {
        var work = Path.of(args[0]);
        var sources = Files.readAllLines(work.resolve("files.txt"));
        var converter = new GoConverter(work.toFile());
        converter.setModuleBaseDir(work.resolve("source").toString());
        System.out.println("F\tfile\tcyclomatic_total\tnamed_functions\tfunction_nodes\tnamed_over_15\tfunction_point_sum");
        for (int start = 0; start < sources.size(); start += 64) {
            measure(work, sources.subList(start, Math.min(sources.size(), start + 64)), converter);
        }
        System.exit(0);
    }

    private static int score(org.sonar.plugins.go.api.Tree tree) {
        return new CyclomaticComplexityVisitor().complexityTrees(tree).size();
    }

    private static void measure(Path work, List<String> sources, GoConverter converter) throws Exception {
        var files = new LinkedHashMap<String, String>();
        for (var relative : sources) {
            var file = work.resolve("source").resolve(relative);
            files.put(file.toString(), Files.readString(file));
        }
        var parsed = converter.parse(files, "fixture");
        for (var relative : sources) {
            var ast = parsed.get(work.resolve("source").resolve(relative).toString());
            if (ast == null || ast.isError()) {
                throw new IllegalStateException(relative + ": " + (ast == null ? "missing AST" : ast.error()));
            }
            var tree = ast.tree();
            var functions = tree.descendants().filter(FunctionDeclarationTree.class::isInstance)
                    .map(FunctionDeclarationTree.class::cast).toList();
            var named = functions.stream().filter(f -> f.name() != null).toList();
            var over = named.stream().filter(f -> score(f) > 15).count();
            var sum = functions.stream().mapToInt(SonarCyclomaticFunctions::score).sum();
            System.out.printf("F\t%s\t%d\t%d\t%d\t%d\t%d%n", relative, score(tree), named.size(), functions.size(), over, sum);
            for (var f : functions) {
                System.out.printf("N\t%s\t%d\t%s\t%d\t%s%n", relative, f.textRange().start().line(),
                        f.name() == null ? "-" : f.name().name(), score(f), f.body() == null ? "nobody" : "body");
            }
        }
    }
}

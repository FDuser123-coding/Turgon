package legacy

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Module is a Java connector module translated from a program: the
// program's logic runs in the connector, over the record its copybook
// describes. Nothing deploys it: a person reviews the code, its tests and
// REVIEW.md, adds it to connectors/settings.gradle.kts and builds it.
type Module struct {
	// Name is the module's directory and connector name (legacy-ordprc).
	Name string
	// Files are the module's files by path relative to its directory.
	Files map[string][]byte
	// Translated is whether the logic was translated (by the advisor), or
	// only scaffolded around the program's logic kept as a comment.
	Translated bool
}

var javaIdentRE = regexp.MustCompile(`[^A-Za-z0-9]`)

// Translate builds a connector module for p, with t's translation or,
// when t is nil, a scaffold whose run method says it is not translated.
// p needs an interface (its LINKAGE SECTION, or a copybook given for it).
func Translate(p Program, t *Translation) (*Module, error) {
	if strings.TrimSpace(p.Interface) == "" {
		return nil, fmt.Errorf("%s has no interface record: give its record's copybook (--copybook) so the connector knows the fields it works on", p.Name)
	}
	lower := strings.ToLower(javaIdentRE.ReplaceAllString(p.Name, ""))
	if lower == "" || lower[0] >= '0' && lower[0] <= '9' {
		lower = "p" + lower
	}
	class := strings.ToUpper(lower[:1]) + lower[1:]
	pkg := "dev.turgon.connector.legacy." + lower
	dir := "src/main/java/" + strings.ReplaceAll(pkg, ".", "/") + "/"
	testDir := "src/test/java/" + strings.ReplaceAll(pkg, ".", "/") + "/"
	m := &Module{Name: "legacy-" + lower, Files: map[string][]byte{}, Translated: t != nil}
	put := func(path, s string) { m.Files[path] = []byte(s) }

	put("build.gradle.kts", fmt.Sprintf(`// Translated from %s by turgon legacy translate: review REVIEW.md first.
plugins {
    `+"`java-library`"+`
    application
}

dependencies {
    api(project(":sdk"))
    // The mainframe connector's copybook codec: records are checked
    // against the program's own copybook.
    implementation(project(":mainframe"))
}

application {
    mainClass.set("dev.turgon.connector.sdk.ConnectorServer")
    applicationName = "turgon-connector-%s"
}
`, p.File, m.Name))
	put("src/main/resources/"+lower+".cpy", Copybook(p.Interface))
	put("src/main/resources/META-INF/services/dev.turgon.connector.sdk.Connector", pkg+"."+class+"Connector\n")

	put(dir+class+"Connector.java", fmt.Sprintf(`package %[1]s;

import dev.turgon.connector.sdk.Capability;
import dev.turgon.connector.sdk.Connector;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.util.EnumSet;
import java.util.Set;

/** %[2]s's logic (%[3]s), translated to run in the connector. */
public final class %[4]sConnector implements Connector {
    public static final String NAME = "%[5]s";
    public static final String VERSION = "0.1.0";

    @Override
    public String name() {
        return NAME;
    }

    @Override
    public String version() {
        return VERSION;
    }

    @Override
    public Set<Capability> capabilities() {
        return EnumSet.of(Capability.SIMULATE, Capability.CHECK);
    }

    @Override
    public Endpoint bind(EndpointConfig endpoint) throws Exception {
        return new %[4]sEndpoint();
    }
}
`, pkg, p.Name, p.File, class, m.Name))

	put(dir+class+"Endpoint.java", fmt.Sprintf(`package %[1]s;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.turgon.connector.mainframe.Copybook;
import dev.turgon.connector.sdk.CheckResult;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.Endpoint;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.List;

/**
 * Runs %[2]s's logic on a record: the payload's fields, by their COBOL
 * names, are checked against the program's copybook (sizes, pictures),
 * then run through the translated logic; the result is the record as the
 * program leaves it. The logic is a computation: a retried call computes
 * the same record again.
 */
final class %[3]sEndpoint implements Endpoint {
    static final Copybook RECORD = load();

    static Copybook load() {
        try (InputStream in = %[3]sEndpoint.class.getResourceAsStream("/%[4]s.cpy")) {
            return Copybook.parse(new String(in.readAllBytes(), StandardCharsets.UTF_8), "IBM037");
        } catch (IOException | ConnectorException.Invalid e) {
            throw new IllegalStateException("the copybook of %[2]s: " + e.getMessage(), e);
        }
    }

    /** The payload as the program would see it: encoded and decoded with its copybook. */
    static ObjectNode record(JsonNode payload) throws ConnectorException.Invalid {
        if (payload == null || !payload.isObject()) {
            throw new ConnectorException.Invalid("the payload must be an object of %[2]s's fields");
        }
        return RECORD.decode(RECORD.encode(payload));
    }

    static ObjectNode run(JsonNode payload) throws Exception {
        ObjectNode rec = record(payload);
        try {
            %[3]sProgram.run(rec);
        } catch (UnsupportedOperationException e) {
            throw new ConnectorException.Unsupported(e.getMessage());
        } catch (ArithmeticException | IllegalArgumentException e) {
            throw new ConnectorException.Rejected("%[2]s: " + e.getMessage());
        }
        // The record as the program would leave it: a value its picture
        // cannot hold is refused, where COBOL would cut its high digits.
        try {
            return RECORD.decode(RECORD.encode(rec));
        } catch (ConnectorException.Invalid e) {
            throw new ConnectorException.Rejected("%[2]s's result does not fit its record: " + e.getMessage());
        }
    }

    @Override
    public JsonNode simulate(String operation, JsonNode payload) throws Exception {
        return run(payload);
    }

    @Override
    public JsonNode commit(String operation, String idempotencyKey, JsonNode payload) throws Exception {
        return run(payload);
    }

    @Override
    public List<CheckResult> check() {
        return List.of(CheckResult.pass("copybook", "%[2]s's record is " + RECORD.length() + " bytes"));
    }
}
`, pkg, p.Name, class, lower))

	body := "        throw new UnsupportedOperationException(\"" + p.Name + " is not translated yet: see REVIEW.md\");\n"
	var imports []string
	if t != nil {
		body = indent(t.Body, "        ")
		for _, imp := range t.Imports {
			imp = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(imp), "import "), ";")
			if imp != "" {
				imports = append(imports, "import "+imp+";")
			}
		}
	}
	put(dir+class+"Program.java", fmt.Sprintf(`package %[1]s;

import com.fasterxml.jackson.databind.node.ObjectNode;
import java.math.BigDecimal;
import java.math.RoundingMode;
%[2]s
/**
 * %[3]s (%[4]s) %[5]s.
 *
 * <p>rec holds the program's record: fields by their COBOL names, text as
 * strings, numbers as decimals with their pictures' scales, groups as
 * objects and OCCURS as arrays. run changes it as the program changes its
 * record.
 */
final class %[6]sProgram {
    private %[6]sProgram() {}

    @SuppressWarnings("unused")
    static void run(ObjectNode rec) {
%[7]s    }

    /** Keeps the compiler quiet about imports the translation may not use. */
    @SuppressWarnings("unused")
    private static final Class<?>[] USED = {BigDecimal.class, RoundingMode.class};
}

/*
 * The program's logic, as written (%[4]s):
 *
%[8]s */
`, pkg, strings.Join(imports, "\n"), p.Name, p.File,
		map[bool]string{true: "translated by the advisor: every line needs a person's review against the original below", false: "scaffolded: its logic is below, to translate by hand"}[t != nil],
		class, body, commentBlock(p.Procedure)))

	var cases []Case
	if t != nil {
		cases = t.Cases
	}
	var tests strings.Builder
	for i, c := range cases {
		in, _ := json.Marshal(c.Input)
		exp, _ := json.Marshal(c.Expect)
		fmt.Fprintf(&tests, `
    @Test
    void case%d() throws Exception {
        // %s
        expect(%s, %s);
    }
`, i+1, lineComment(c.Name), javaString(string(in)), javaString(string(exp)))
	}
	put(testDir+class+"ProgramTest.java", fmt.Sprintf(`package %[1]s;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import java.util.Map;
import org.junit.jupiter.api.Test;

/** Cases drawn from %[2]s's logic%[3]s. Add cases from production records before relying on it. */
class %[4]sProgramTest {
    static final ObjectMapper JSON = new ObjectMapper();

    @Test
    void copybookParses() {
        assertTrue(%[4]sEndpoint.RECORD.length() > 0);
    }

    static void expect(String input, String expected) throws Exception {
        JsonNode out = %[4]sEndpoint.run(JSON.readTree(input));
        for (Map.Entry<String, JsonNode> e : JSON.readTree(expected).properties()) {
            JsonNode got = out.path(e.getKey());
            if (e.getValue().isNumber() && got.isNumber()) {
                assertEquals(0, e.getValue().decimalValue().compareTo(got.decimalValue()), e.getKey() + ": " + got);
            } else {
                assertEquals(e.getValue().asText().strip(), got.asText().strip(), e.getKey());
            }
        }
    }
%[5]s}
`, pkg, p.Name, map[bool]string{true: " by the advisor", false: ""}[t != nil], class, tests.String()))

	put("REVIEW.md", review(p, t, m.Name, class))
	return m, nil
}

// Zip is the module as a zip archive, its files under its name's directory.
func (m *Module) Zip() ([]byte, error) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	paths := make([]string, 0, len(m.Files))
	for p := range m.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		f, err := z.Create(m.Name + "/" + p)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(m.Files[p]); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Write writes the module under dir, refusing to overwrite a file.
func (m *Module) Write(dir string) error {
	for path := range m.Files {
		if _, err := os.Stat(filepath.Join(dir, path)); err == nil {
			return fmt.Errorf("%s already exists: translate into a new directory", filepath.Join(dir, path))
		}
	}
	for path, data := range m.Files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func review(p Program, t *Translation, name, class string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Review: %s\n\n", name)
	fmt.Fprintf(&b, "Translated from `%s` (%s). Nothing deploys this module: a person reviews it, then builds and ships it like any connector.\n\n", p.File, p.Language)
	if t == nil {
		b.WriteString("**Not translated.** No advisor was used: `" + class + "Program.run` throws, and the program's logic is in a comment at the end of the file. Translate it by hand, or run `turgon legacy translate` again with `--ai`.\n\n")
	} else {
		b.WriteString("**Translated by an AI agent.** Read `" + class + "Program.java` line by line against the original logic at its end: arithmetic (scales, rounding, truncation), conditions, and what happens on bad input.\n\n")
		if len(t.Unclear) > 0 {
			b.WriteString("## What the translation could not follow\n\n")
			for _, u := range t.Unclear {
				fmt.Fprintf(&b, "- %s\n", u)
			}
			b.WriteString("\n")
		}
	}
	b.WriteString("## Checklist\n\n")
	b.WriteString("- [ ] The logic matches the program, including edge cases (zero, negative, maximum values, empty text).\n")
	b.WriteString("- [ ] The tests pass, and cases taken from production records (inputs and the program's outputs) are added.\n")
	if p.Direction == "write" || len(p.Tables) > 0 {
		fmt.Fprintf(&b, "- [ ] The program reads or writes data (%s): the translation must not; where it needs it, call the system through another connector in the recipe instead.\n", or(strings.Join(p.Tables, ", "), "files"))
	}
	b.WriteString("- [ ] Add `include(\"" + name + "\")` to connectors/settings.gradle.kts, run `gradle :" + name + ":build`, and write its manifest (see examples/connectors/mainframe.yaml) before a connection uses it.\n")
	return b.String()
}

func indent(s, prefix string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString(prefix + line + "\n")
	}
	return b.String()
}

func commentBlock(s string) string {
	// Java reads \u escapes even in comments.
	s = strings.NewReplacer("*/", "* /", `\u`, `\ u`).Replace(s)
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(" * " + line + "\n")
	}
	return b.String()
}

// lineComment makes s safe in a Java line comment: on one line (Java
// also ends a line at \r) and without unicode escapes, which Java reads
// before comments.
func lineComment(s string) string {
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", `\u`, `\ u`).Replace(s)
}

// javaString quotes s as a Java string literal.
func javaString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

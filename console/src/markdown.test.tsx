import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Markdown } from "./markdown";

describe("Markdown", () => {
  it("renders headings, tables, lists and code as text, never as HTML", () => {
    const html = renderToStaticMarkup(
      <Markdown text={"# Legacy analysis\n\n| Program | Does |\n|---|---|\n| ORDCRT | write |\n\n- run `turgon legacy translate`\n- <script>alert(1)</script>\n\nA **bold** line."} />,
    );
    expect(html).toContain("<h2>Legacy analysis</h2>");
    expect(html).toContain("<th>Program</th>");
    expect(html).toContain("<td>ORDCRT</td>");
    expect(html).not.toContain("<td>---</td>");
    expect(html).toContain("<code>turgon legacy translate</code>");
    expect(html).toContain("&lt;script&gt;");
    expect(html).toContain("<strong>bold</strong>");
  });

  it("takes a line starting with # that is no heading as text, and ends", () => {
    const html = renderToStaticMarkup(<Markdown text={"intro\n#include x\n#\n#####x"} />);
    expect(html).toContain("#include x");
    expect(html).toContain("#####x");
  });
});

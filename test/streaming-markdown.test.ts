import { expect, test } from "bun:test";
import { parser, parser_end, parser_write, Token } from "streaming-markdown";
import { copiedMathFormulas, copiedMathMarkdown, mathFormulas, mathMarkdown } from "./fixtures/markdown-math";

test("inline code requires a complete matching backtick run, including in tables", () => {
  const source = "| Language | Syntax | Result |\n|---|---|---|\n| Python | ` ```python ` | yes |\n| JS | ` ```javascript ` | yes |\n\nDouble ticks: ``a ` b``.\n";
  for (const size of [1, 2, 7, 64, source.length]) {
    const spans: string[] = [];
    const stack: number[] = [];
    let cells = 0;
    const p = parser({ data: null,
      add_token: (_, token) => { stack.push(token); if (token === Token.Code_Inline) spans.push(""); if (token === Token.Table_Cell) cells++; },
      end_token: () => { stack.pop(); },
      add_text: (_, text) => { if (stack.at(-1) === Token.Code_Inline) spans[spans.length - 1] += text; },
      set_attr: () => {},
    });
    for (let i = 0; i < source.length; i += size) parser_write(p, source.slice(i, i + size));
    parser_end(p);
    expect(spans).toEqual(["```python", "```javascript", "a ` b"]);
    expect(cells).toBe(9);
  }
});


function parseMath(source: string, size: number, opts?: { basic?: boolean; math?: boolean }) {
  const equations: { type: number; text: string }[] = [];
  const stack: { type: number; text: string }[] = [];
  let prose = "";
  const p = parser({ data: null,
    add_token: (_, type) => {
      const node = { type, text: "" }; stack.push(node);
      if (type === Token.Equation_Block || type === Token.Equation_Inline) equations.push(node);
    },
    end_token: () => { stack.pop(); },
    add_text: (_, text) => {
      const node = stack.at(-1);
      if (node?.type === Token.Equation_Block || node?.type === Token.Equation_Inline) node.text += text;
      else prose += text;
    },
    set_attr: () => {},
  }, opts);
  for (let i = 0; i < source.length; i += size) parser_write(p, source.slice(i, i + size));
  parser_end(p);
  return { equations, prose };
}

test("display math accepts same-line content and trailing opener spaces without consuming prose", () => {
  for (const size of [1, 2, 3, 7, 64, mathMarkdown.length]) {
    const { equations, prose } = parseMath(mathMarkdown, size);
    expect(equations.map((eq) => eq.text.trim())).toEqual(mathFormulas);
    expect(equations.map((eq) => eq.type)).toEqual([
      Token.Equation_Inline, Token.Equation_Inline, Token.Equation_Block,
      Token.Equation_Block, Token.Equation_Block, Token.Equation_Block, Token.Equation_Inline,
    ]);
    expect(prose).toContain("Gaussian integral:");
    expect(prose).toContain("Famous sum:");
    expect(prose).toContain("Matrix product:");
    expect(prose).toContain("Text after math.");
  }
});

test("math preserves escapes and closes only on its own unescaped delimiter", () => {
  const source = String.raw`$\text{\$5} + x$) then \(\text{$} + y\) and \[a \\] b\] end.

Code: ` + '`$x$` and\n\n```tex\n$$x$$\n```\n';
  for (const size of [1, 2, 7, source.length]) {
    const { equations, prose } = parseMath(source, size);
    expect(equations.map((eq) => eq.text)).toEqual([String.raw`\text{\$5} + x`, String.raw`\text{$} + y`, String.raw`a \\] b`]);
    expect(prose).toContain(") then");
    expect(prose).toContain("end.");
    expect(prose).toContain("$$x$$");
  }
});

test("copied math preserves literal underscores and repeated equals signs", () => {
  for (const size of [1, 7, copiedMathMarkdown.length]) {
    const { equations, prose } = parseMath(copiedMathMarkdown, size);
    expect(equations.map((eq) => eq.text.trim())).toEqual(copiedMathFormulas);
    expect(prose).toContain("Text after math.");
  }
});

test("math: false disables $, $$, \\(...\\), and \\[...\\] while preserving bold, lists, links, and shell vars like $SWARM_SCRATCH", () => {
  const source = [
    'OWN ONLY: "$SWARM_SCRATCH/game-blueprint.md" (write "$SWARM_SCRATCH/tech-recon.md").',
    "Also keep **bold**, $$x^2 + y^2$$, \\(a + b\\), \\[c + d\\], and [doc](README.md) working.",
  ].join("\n\n");

  for (const size of [1, 3, 17, source.length]) {
    const tokens: number[] = [];
    let prose = "";
    const p = parser({
      data: null,
      add_token: (_, type) => { tokens.push(type); },
      end_token: () => {},
      add_text: (_, text) => { prose += text; },
      set_attr: () => {},
    }, { math: false });
    for (let i = 0; i < source.length; i += size) parser_write(p, source.slice(i, i + size));
    parser_end(p);

    expect(tokens).not.toContain(Token.Equation_Inline);
    expect(tokens).not.toContain(Token.Equation_Block);
    expect(tokens).toContain(Token.Strong_Ast);
    expect(tokens).toContain(Token.Link);
    expect(prose).toContain('"$SWARM_SCRATCH/game-blueprint.md"');
    expect(prose).toContain('"$SWARM_SCRATCH/tech-recon.md"');
    expect(prose).toContain("$$x^2 + y^2$$");
    expect(prose).toContain("(a + b)");
    expect(prose).toContain("[c + d]");
  }
});

test("basic: true also leaves math disabled by default", () => {
  const source = 'Check "$SWARM_SCRATCH/a.md" and "$BRAIN_DIR/b.md" plus $$x$$ and \\(y\\).';
  for (const size of [1, 5, source.length]) {
    const { equations, prose } = parseMath(source, size, { basic: true });
    expect(equations).toEqual([]);
    expect(prose).toContain('"$SWARM_SCRATCH/a.md"');
    expect(prose).toContain('"$BRAIN_DIR/b.md"');
    expect(prose).toContain("$$x$$");
  }
});

test("single-dollar inline math never opens after currency/word prefixes or whitespace and aborts on newline", () => {
  const source = [
    "Preço: R$50 ou US$100 e foo$bar não abrem math.",
    "Espaço depois de $ também não abre $ aqui.",
    "Variável solta $SWARM_SCRATCH sem fechar na linha",
    "Próxima linha com **negrito** e fórmula válida $x^2 + 1$.",
  ].join("\n");
  for (const size of [1, 3, 17, source.length]) {
    const validEqs: string[] = [];
    const abortedEqs: string[] = [];
    const stack: { type: number; text: string }[] = [];
    let strongCount = 0;
    const p = parser({
      data: null,
      add_token: (_, type) => {
        stack.push({ type, text: "" });
        if (type === Token.Strong_Ast) strongCount++;
      },
      end_token: () => {
        const node = stack.pop();
        if (node?.type === Token.Equation_Inline) {
          if (p.equation_end === "") abortedEqs.push(node.text);
          else validEqs.push(node.text);
        }
      },
      add_text: (_, text) => {
        const top = stack.at(-1);
        if (top) top.text += text;
      },
      set_attr: () => {},
    });
    for (let i = 0; i < source.length; i += size) parser_write(p, source.slice(i, i + size));
    parser_end(p);
    expect(validEqs).toEqual(["x^2 + 1"]);
    expect(abortedEqs).toEqual(["SWARM_SCRATCH sem fechar na linha"]);
    expect(strongCount).toBe(1);
  }
});

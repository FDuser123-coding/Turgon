import { expect, fits, test } from "./fixtures";

test("an operator tests an AI agent and turns one off, which the Legacy code page then leaves out", async ({ page, errors }) => {
  void errors;
  await page.goto("/agents");
  const cards = page.locator("article.agent");
  await expect(cards).toHaveCount(4);
  // Where each agent's sources go, and an agent whose credentials are missing.
  const bedrock = cards.filter({ hasText: "bedrock-llama" });
  await expect(bedrock).toContainText("unavailable");
  await expect(bedrock).toContainText("no EC2 IMDS role found");
  await expect(bedrock.getByRole("button", { name: "Test" })).toBeDisabled();
  await expect(cards.filter({ hasText: "local-qwen" })).toContainText("in your network");

  // A test with the sample programs; gemini's translation runs out of tokens.
  const gemini = cards.filter({ hasText: "gemini" });
  await expect(gemini).toContainText("never");
  await gemini.getByRole("button", { name: "Test" }).click();
  await expect(gemini).toContainText("Mappings ok");
  await expect(gemini).toContainText("Translation failed");
  await expect(gemini).toContainText("ran out of output tokens");

  // Turned off with a reason; no longer offered on the Legacy code page.
  await gemini.getByRole("button", { name: "Turn off" }).click();
  const off = gemini.getByRole("button", { name: "Turn off" });
  await expect(off).toBeDisabled();
  await gemini.getByLabel("Why turn gemini off").fill("translations cut short: raise maxTokens first");
  await off.click();
  await expect(gemini).toContainText("off");
  await expect(gemini).toContainText("translations cut short");
  await fits(page);

  await page.getByRole("link", { name: "Legacy code" }).click();
  await page.getByRole("button", { name: "Use the sample programs" }).click();
  const options = page.getByLabel("AI agent").locator("option");
  await expect(options).toHaveText(["None", "claude · claude-opus-5-5", "local-qwen · qwen2.5-coder:32b"]);
});

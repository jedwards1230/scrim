import { appendFileSync } from "node:fs";

// Only the spec's test title and duration belong in the job summary. Steps,
// errors, attachments and captured output can contain token-bearing URLs.
export default class Timings {
  tests = [];

  constructor({ browserName }) {
    this.browserName = browserName;
  }

  onTestEnd(test, result) {
    this.tests.push({ title: test.title, duration: result.duration });
  }

  onEnd() {
    if (!this.tests.length) return;
    const slowest = this.tests.sort((a, b) => b.duration - a.duration).slice(0, 5);
    const lines = slowest.map(({ title, duration }) => `    ${(duration / 1000).toFixed(2)}s  ${title}`);
    appendFileSync(process.env.GITHUB_STEP_SUMMARY, `### Slowest browser tests (${this.browserName})\n\n${lines.join("\n")}\n\n`);
  }
}

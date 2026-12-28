import assert from "node:assert/strict";
import { test, type TestContext } from "node:test";
import { Sync, type Reply, type State } from "./sync.ts";

/** A document and a hub that holds one file, with the clock under the test's control. */
function setup(t: TestContext, opened = "one\ntwo\nthree\n") {
  t.mock.timers.enable({ apis: ["setTimeout", "Date"] });
  const hub = {
    text: opened,
    version: 1,
    saves: [] as string[],
    reads: 0,
    /** Statuses for the next saves. 0 with `lost` set: the save is made and its answer lost. */
    answers: [] as number[],
    readAnswers: [] as number[],
    lost: false,
    /** How long an answer takes. */
    slow: 0,
    open: 0,
    async read(): Promise<Reply> {
      hub.reads++;
      const status = hub.readAnswers.shift() ?? 200;
      return status === 200 ? { status, version: `v${hub.version}`, text: hub.text } : { status };
    },
    async save(text: string, version: string): Promise<Reply> {
      assert.equal(++hub.open, 1, "one save at a time");
      if (hub.slow) await new Promise((resolve) => setTimeout(resolve, hub.slow));
      hub.open--;
      const status = hub.answers.shift() ?? 204;
      const write = () => {
        hub.text = text;
        hub.version++;
        hub.saves.push(text);
      };
      if (status !== 204) {
        if (hub.lost) write();
        return { status };
      }
      if (version !== `v${hub.version}`) return { status: 409 };
      write();
      return { status, version: `v${hub.version}` };
    },
    /** Somebody else writes. */
    write(text: string) {
      hub.text = text;
      hub.version++;
      sync.changed();
    },
  };
  const doc = { text: opened, shown: [] as string[], composing: false, read: () => doc.text, show: (text: string) => void doc.shown.push((doc.text = text)), busy: () => doc.composing };
  const states: State[] = [];
  const sync = new Sync(doc, hub, { text: opened, version: "v1" }, (state) => states.push(state));
  const type = (text: string) => {
    doc.text = text;
    sync.edited();
  };
  /** Lets time pass, and everything that follows from it. */
  const pass = async (ms: number) => {
    for (let left = ms; left >= 0; left -= 50) {
      for (let i = 0; i < 20; i++) await Promise.resolve();
      if (left > 0) t.mock.timers.tick(Math.min(50, left));
    }
  };
  return { hub, doc, sync, states, type, pass, kinds: () => states.map((state) => state.kind) };
}

test("saves shortly after the last change, and at least every few seconds", async (t) => {
  const { hub, type, pass, kinds } = setup(t);
  type("one!\n");
  await pass(500);
  type("one!!\n");
  await pass(700);
  assert.deepEqual(hub.saves, []);
  await pass(150);
  assert.deepEqual(hub.saves, ["one!!\n"]);
  assert.deepEqual(kinds(), ["saving", "saved"]);

  for (let i = 0; i < 24; i++) {
    type(`typing ${i}\n`);
    await pass(250);
  }
  assert.equal(hub.saves.length, 2, "one more save while typing for six seconds");
});

test("a change elsewhere is taken in without a save", async (t) => {
  const { hub, doc, pass, states } = setup(t);
  hub.write("one\ntwo\nTHREE\n");
  await pass(50);
  assert.deepEqual(doc.shown, ["one\ntwo\nTHREE\n"]);
  assert.deepEqual([hub.saves, states], [[], []]);
});

test("a save that lost the race is merged and sent again", async (t) => {
  const { hub, doc, type, pass, sync } = setup(t);
  type("ONE\ntwo\nthree\n");
  hub.text = "one\ntwo\nTHREE\n"; // and the page hasn't heard
  hub.version++;
  await pass(1000);
  assert.equal(hub.text, "ONE\ntwo\nTHREE\n");
  assert.equal(doc.text, hub.text);
  assert.equal(sync.state.kind, "saved");
});

test("nothing is saved during a clash, and either side can be kept", async (t) => {
  for (const [keep, want] of [["mine", "one\nMINE\nthree\nmore\n"], ["theirs", "one\nTHEIRS\nthree\nmore\n"]] as const) {
    await t.test(keep, async (t) => {
      const { hub, doc, type, pass, sync } = setup(t);
      type("one\nMINE\nthree\n");
      hub.write("one\nTHEIRS\nthree\n");
      await pass(50);
      assert.deepEqual(sync.state, { kind: "clash", clashes: [{ mine: "MINE", theirs: "THEIRS" }] });
      assert.equal(sync.unsaved(), null, "nothing to send if the page closes: it would be refused");
      type("one\nMINE\nthree\nmore\n");
      await pass(10000);
      assert.deepEqual(hub.saves, []);
      assert.equal((await sync.flush()).kind, "clash");

      sync.settle(keep);
      await pass(50);
      assert.equal(hub.text, want);
      assert.equal(doc.text, want);
      assert.equal(sync.state.kind, "saved");
    });
  }
});

test("a clash goes away by itself when the other side takes its change back", async (t) => {
  const { hub, type, pass, sync } = setup(t);
  type("one\nMINE\nthree\n");
  hub.write("one\nTHEIRS\nthree\n");
  await pass(50);
  hub.write("one\ntwo\nthree\n");
  await pass(1000);
  assert.equal(sync.state.kind, "saved");
  assert.equal(hub.text, "one\nMINE\nthree\n");
});

test("keeps trying while the hub is away, then saves the latest text once", async (t) => {
  const { hub, type, pass, kinds, sync } = setup(t);
  hub.answers = [0, 502];
  hub.readAnswers = [0];
  type("first\n");
  await pass(1000);
  assert.equal(sync.state.kind, "retrying");
  type("second\n");
  await pass(20000);
  assert.deepEqual(hub.saves, ["second\n"]);
  assert.deepEqual(kinds(), ["saving", "retrying", "saved"]);
});

test("a save whose answer got lost doesn't clash with itself", async (t) => {
  const { hub, type, pass, sync } = setup(t);
  hub.answers = [0];
  hub.lost = true;
  type("one\nMINE\nthree\n");
  await pass(900);
  assert.equal(sync.state.kind, "retrying");
  type("one\nMINE, and more\nthree\n");
  await pass(5000);
  assert.equal(sync.state.kind, "saved");
  assert.equal(hub.text, "one\nMINE, and more\nthree\n");
});

test("somebody going back to a text saved from here is respected", async (t) => {
  const { hub, doc, type, pass } = setup(t);
  type("one\nfirst\nthree\n");
  await pass(1000);
  type("one\nsecond\nthree\n");
  await pass(1000);
  hub.write("one\nfirst\nthree\n");
  await pass(1000);
  assert.equal(doc.text, "one\nfirst\nthree\n");
  assert.equal(hub.text, "one\nfirst\nthree\n");
});

test("stops when saving is refused, and tries again at the next change", async (t) => {
  const { hub, type, pass, states, sync } = setup(t);
  hub.answers = [401];
  type("mine\n");
  await pass(60000);
  assert.deepEqual(sync.state, { kind: "stopped", status: 401 });
  assert.deepEqual(hub.saves, []);
  type("mine too\n");
  await pass(1000);
  assert.deepEqual(hub.saves, ["mine too\n"]);
  assert.deepEqual(states.at(-1), { kind: "saved" });
});

test("a change from outside waits until a character is composed", async (t) => {
  const { hub, doc, pass } = setup(t);
  doc.composing = true;
  hub.write("other\n");
  await pass(1000);
  assert.deepEqual(doc.shown, []);
  doc.composing = false;
  await pass(200);
  assert.deepEqual(doc.shown, ["other\n"]);
});

test("finishing saves at once and says how it went", async (t) => {
  const { hub, doc, sync } = setup(t);
  doc.text = "typed just now\n"; // before the editor said so
  assert.equal((await sync.flush()).kind, "saved");
  assert.equal(hub.text, "typed just now\n");
  hub.answers = [0];
  doc.text = "and this\n";
  assert.deepEqual(sync.unsaved(), { text: "and this\n", version: "v2" });
  assert.equal((await sync.flush()).kind, "retrying");
});

test("losing the connection with nothing to save isn't announced", async (t) => {
  const { hub, sync, pass, states } = setup(t);
  hub.readAnswers = [0];
  sync.changed();
  await pass(3000);
  assert.deepEqual(states, []);
  assert.equal(hub.reads, 2);
});

test("what is typed during a clash is never settled unseen", async (t) => {
  const clash = { mine: "ONE", theirs: "1" };
  for (const wait of [0, 1000]) {
    await t.test(wait ? "the clash shown follows" : "settling shows it first", async (t) => {
      const { hub, doc, type, pass, sync } = setup(t);
      type("ONE\ntwo\nthree\n");
      hub.write("1\ntwo\n3\n");
      await pass(50);
      assert.deepEqual(sync.state, { kind: "clash", clashes: [clash] });
      type("ONE\ntwo\nTHREE\n");
      await pass(wait);
      if (!wait) sync.settle("theirs");
      assert.deepEqual(sync.state, { kind: "clash", clashes: [clash, { mine: "THREE", theirs: "3" }] });
      assert.equal(doc.text, "ONE\ntwo\nTHREE\n");
      assert.deepEqual(hub.saves, []);
      sync.settle("mine");
      await pass(50);
      assert.equal(hub.text, "ONE\ntwo\nTHREE\n");
      assert.equal(sync.state.kind, "saved");
    });
  }
});

test("typing the clash away settles it", async (t) => {
  const { hub, type, pass, sync, states } = setup(t);
  type("ONE\ntwo\nthree\n");
  hub.write("1\ntwo\nthree\n");
  await pass(50);
  type("ONE\ntwo\nthree\nmore\n");
  await pass(2000);
  assert.equal(states.filter((state) => state.kind === "clash").length, 1, "the same clash is told once");
  type("one\ntwo\nthree\nmore\n");
  await pass(1000);
  assert.equal(sync.state.kind, "saved");
  assert.equal(hub.text, "1\ntwo\nthree\nmore\n");
});

test("a save that is made long after it was given up doesn't come back twice", async (t) => {
  const { hub, type, pass, sync } = setup(t);
  hub.answers = [0];
  type("one\ntwo\nthree\nfoo\n");
  await pass(900);
  hub.answers = [409]; // the first save lands just before the second one
  type("one\ntwo\nthree\nfoo bar\n");
  const { read } = hub;
  hub.read = async () => {
    const reply = await read();
    if (hub.reads === 1) {
      hub.text = "one\ntwo\nthree\nfoo\n";
      hub.version++;
    }
    return reply;
  };
  await pass(5000);
  assert.equal(hub.text, "one\ntwo\nthree\nfoo bar\n");
  assert.equal(sync.state.kind, "saved");
});

test("a save somebody has gone on from, though its answer got lost, is not added twice", async (t) => {
  const { hub, type, pass, sync } = setup(t);
  hub.answers = [0];
  hub.lost = true;
  type("one\ntwo\nthree\nhelo world\n");
  await pass(900);
  type("one\ntwo\nthree\nhello world\n");
  hub.write("ONE\ntwo\nthree\nhelo world\n");
  await pass(5000);
  assert.equal(hub.text, "ONE\ntwo\nthree\nhello world\n");
  assert.equal(sync.state.kind, "saved");
});

test("what is typed during a save is saved next, and not called saved before", async (t) => {
  const { hub, type, pass, sync } = setup(t);
  hub.slow = 2000;
  type("first\n");
  await pass(1000);
  type("second\n");
  await pass(1900);
  assert.deepEqual(hub.saves, ["first\n"]);
  assert.deepEqual(sync.unsaved(), { text: "second\n", version: "v2" });
  assert.equal(sync.state.kind, "saving");
  await pass(4000);
  assert.deepEqual(hub.saves, ["first\n", "second\n"]);
  assert.equal(sync.state.kind, "saved");
});

test("finishing doesn't wait for a hub that is away", async (t) => {
  const { hub, type, pass, sync } = setup(t);
  type("typed\n");
  hub.readAnswers = Array(100).fill(0);
  sync.changed();
  type("one\ntwo\nthree\n"); // and undone
  let finished: State | undefined;
  void sync.flush().then((state) => (finished = state));
  await pass(1000);
  assert.equal(finished?.kind, "saved", "nothing is left to save");
  assert.ok(hub.reads < 5, `${hub.reads} reads in a second`);
});

test("asks a hub that is away less and less often", async (t) => {
  const { hub, type, pass } = setup(t);
  hub.answers = [0];
  hub.readAnswers = Array(1000).fill(0);
  type("mine\n");
  await pass(60000);
  assert.ok(hub.reads >= 4 && hub.reads <= 7, `${hub.reads} reads in a minute`);
});

test("a clash is not done with when saving stops", async (t) => {
  const { hub, sync, type, pass } = setup(t);
  type("ONE\ntwo\nthree\n");
  hub.write("uno\ntwo\nthree\n");
  await pass(100);
  assert.equal(sync.state.kind, "clash");
  hub.readAnswers = [401];
  sync.changed();
  await pass(100);
  assert.deepEqual(sync.state, { kind: "stopped", status: 401 });
  assert.equal(sync.dirty, true);
});

test("an undone edit is not called saved while the hub may hold it", async (t) => {
  const { hub, sync, type, pass, kinds } = setup(t);
  hub.lost = true;
  hub.answers = [0];
  hub.readAnswers = [0, 0];
  type("one!\ntwo\nthree\n");
  await pass(900);
  type("one\ntwo\nthree\n");
  await pass(1500);
  assert.equal(sync.state.kind, "retrying");
  assert.equal(sync.dirty, true);
  assert.ok(!kinds().includes("saved"));
  await pass(8000);
  assert.equal(sync.state.kind, "saved");
  assert.equal(sync.dirty, false);
  assert.equal(hub.text, "one\ntwo\nthree\n");
});

test("a save that was never made is no reason to stay", async (t) => {
  const { hub, sync, type, pass } = setup(t);
  hub.answers = [0];
  type("one!\ntwo\nthree\n");
  await pass(900);
  type("one\ntwo\nthree\n");
  await pass(3000);
  assert.equal(sync.state.kind, "saved");
  hub.readAnswers = [404];
  sync.changed();
  await pass(100);
  assert.deepEqual(sync.state, { kind: "stopped", status: 404 });
  assert.equal(sync.dirty, false);
});

test("a clash stays on screen while the hub is away", async (t) => {
  const { hub, type, pass, sync } = setup(t);
  type("one\nMINE\nthree\n");
  hub.write("one\nTHEIRS\nthree\n");
  await pass(50);
  hub.readAnswers = [0, 0];
  sync.changed();
  await pass(500);
  assert.equal(sync.state.kind, "clash");
});

import { expect, test } from "bun:test";
import { addFiles } from "./bots_next/attachments.ts";

test("the attachment limit notice names each rejected file in order, keeping everything that fits", () => {
  const four = 4 * 1024 * 1024;
  const file = (name: string, size: number): File => new File([new Uint8Array(size)], name);
  const batch = addFiles([], [
    file("blank.txt", 0), file("big.txt", four + 1), file("a.txt", four),
    file("b.txt", four), file("extra.txt", 1),
  ]);
  expect(batch.files.map((f) => f.name)).toEqual(["a.txt", "b.txt"]);
  expect(batch.refused).toEqual(["blank.txt", "big.txt", "extra.txt"]);
  const many = addFiles([], Array.from({ length: 10 }, (_, i) => file(`note${i + 1}.txt`, 1)));
  expect(many.files).toHaveLength(8);
  expect(many.refused).toEqual(["note9.txt", "note10.txt"]);
});

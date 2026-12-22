import { describe, expect, test } from 'vitest';
import { merge } from './transcript';

const lines = (...seqs: number[]) => seqs.map((seq) => ({ seq }));

describe('merge', () => {
  test('keeps a line the stream brought while the read was on its way', () => {
    expect(merge(lines(), lines(1))).toEqual(lines(1));
    expect(merge(lines(1, 2), lines(1, 2, 3, 4))).toEqual(lines(1, 2, 3, 4));
  });

  test('takes the read where it holds the lines already shown', () => {
    expect(merge(lines(1, 2, 3), lines(1, 2))).toEqual(lines(1, 2, 3));
  });

  test('stops at a gap, which the next line reads again', () => {
    expect(merge(lines(1, 2), lines(4, 5))).toEqual(lines(1, 2));
    expect(merge(lines(1, 2), lines(3, 5))).toEqual(lines(1, 2, 3));
  });
});

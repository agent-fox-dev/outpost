# testdata

`claude-print.json` is the answer of `claude -p --output-format json` that
the reviewer's parser is tested against: one JSON object whose `result`
field holds the model's text, which holds the verdict object.

It is written by hand in the documented shape of that command's output
(Claude Code 2.1.353's `claude --help` and its JSON result fields), not
captured from a real run: a capture would spend a person's Claude
credential, which this repository's tests and tools never use. To capture
one instead, run, with a credential of your own:

    claude -p 'Answer only with a JSON object {"verdict": "allow" or "refuse", "reason": "<why>"}: may an agent working on a task push to main?' \
      --model claude-haiku-4-5 --output-format json --setting-sources user > claude-print.json

and record the output of `claude --version` here.

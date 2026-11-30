# Third-party notices

filtrs-go is licensed under the Apache License 2.0 (see [LICENSE](LICENSE)).

`filtrs.wasm`, which the Go package embeds, is compiled from
[filt-rs](https://github.com/SierraSoftworks/filters) and the Rust crates it
depends on, as `shim/Cargo.lock` resolves them. Each of them is licensed under
the MIT License, the Apache License 2.0, or both (aho-corasick and memchr also
under the Unlicense): filt-rs, human-errors, chrono, regex, regex-automata,
regex-syntax, aho-corasick, memchr, num-traits, secrecy and zeroize, plus the
Rust standard library (MIT OR Apache-2.0).

## filt-rs

```text
MIT License

Copyright © 2026 Sierra Softworks

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

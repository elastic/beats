A value masked this way is replaced together with the word that contains it and one word on each side, so the text around it does not show where the value ended or what it was part of. A word is a run of letters, digits and underscores. For example, if the value is `password`, the text `this passwordless login is fine` becomes `REDACTED is fine`.

This masking has limits:

- It matches the value as written, and as it is escaped in a URL query and in a URL path. It does not match a changed form of the value, such as one that is encoded in base64 or in another way, in lower-case hexadecimal escapes, hashed or split across fields. A value that is a JSON key written with escape sequences is not matched either.
- Values shorter than eight characters are not masked by value. They are masked only where the tracer masks by name: in the headers, query parameters and body fields that it recognizes.
- It does not mask values that the input obtains while it runs, for example a token that it fetches from a server. Those are masked only if they are in a field or header that the tracer masks by name.
- Text near a masked value can still give clues. The length of the redacted text is not shown, but the words outside the one-word margin, and the position of the mask, stay visible.
- Avoid secrets that are a single common word. Such a value also matches inside longer words and in ordinary text, so the trace hides unrelated words, and the places where `REDACTED` appears show where the word occurs. Use a long value instead, such as a passphrase: a value of several words is matched as a whole.
- While values are set, the tracer parses every form and JSON body, whether or not it names a credential field. Tracing large bodies then takes several times as long and uses more memory.

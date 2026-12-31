---
mapped_pages:
  - https://www.elastic.co/guide/en/beats/filebeat/current/faq-deleted-files-are-not-freed.html
applies_to:
  stack: ga
  serverless: ga
---

# Filebeat keeps open file handlers of deleted files for a long time [faq-deleted-files-are-not-freed]

By default, Filebeat opens the files and keeps them open until it reaches the end of them. When the configured output is blocked for a long time (for example, {{es}} or {{ls}} is unavailable), Filebeat can keep file handlers open to files that were deleted from the file system in the meantime. As long as Filebeat keeps the deleted files open, the operating system doesn’t free up the space on disk, which can lead to increased disk utilization or even out-of-disk situations.

To mitigate this issue, you can set the [`close.reader.after_interval`](/reference/filebeat/filebeat-input-filestream.md#filebeat-input-filestream-close-timeout) setting to `5m`. This will ensure every file handler is closed once every 5 minutes, regardless of whether it reached EOF or not. Note that this option can lead to data loss if the file is deleted before Filebeat reaches the end of the file.


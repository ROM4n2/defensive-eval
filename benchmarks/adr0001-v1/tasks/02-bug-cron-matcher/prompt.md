Repair cron.matches(expression, datetime) for valid numeric five-field cron
(minute hour day-of-month month day-of-week). Support comma unions, single
numbers, * and inclusive ranges, with optional positive /step on * or ranges
starting at the field minimum or range start. Sunday is 0 or 7; expand before
normalizing. If both day fields differ from literal *, either can match.
Otherwise honor the restricted day field. All other fields must match.

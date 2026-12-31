# internal/platform

One interface over `gh` and `glab`. How the two differ, and what callers rely on:

- An error from `PostReview` means no review text was posted, so the caller may try again. On GitLab the approval may already be in place. Comments GitLab rejects one by one are returned as indexes instead.
- GitHub posts a review in one request, which needs a body even for a comment-only review.
- GitLab has no such request: the approval goes first, with the head sha, so a rejected approval posts nothing. Then a note, then one discussion per comment.
- GitLab needs `old_line` as well as `new_line` for an unchanged line, and only `new_line` for an added one.
- `gh` prints a GitHub App's bot as `app/<slug>`; the client turns it into `<slug>[bot]`, the form users write in `reviewFilter.authors`.
- `gh pr diff` refuses to print escape characters, so it is asked again with `--allow-escape-sequences` only then: a `gh` that never refuses does not know the flag.
- Paginated output is several JSON arrays in a row, not one.
- GitHub labels go through the REST API: `gh pr edit` reads more of the PR than a GitHub App may be allowed to.
- `platform.New` returns a `Lazy` client: a host that says neither GitHub nor GitLab is an error only once a platform is needed.

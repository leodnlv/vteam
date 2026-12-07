import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import lucode from 'lucode-starlight';

const pages = (...slugs: string[]) => slugs.map((slug) => ({ slug }));

export default defineConfig({
  site: 'https://vteam.leodnlv.com',
  integrations: [
    starlight({
      title: 'vteam',
      description:
        'A virtual development team of Claude Code agents that review your codebase and fix what they find.',
      favicon: '/favicon-32.png',
      head: [{ tag: 'link', attrs: { rel: 'apple-touch-icon', href: '/apple-touch-icon.png' } }],
      customCss: ['./src/styles/theme.css'],
      social: [{ icon: 'github', label: 'GitHub', href: 'https://github.com/leodnlv/vteam' }],
      editLink: { baseUrl: 'https://github.com/leodnlv/vteam/edit/main/docs/' },
      plugins: [
        lucode({
          navLinks: [
            { label: 'Docs', link: '/start/overview/' },
            { label: 'Agents', link: '/agents/' },
            { label: 'Reference', link: '/reference/commands/' },
          ],
          footerText:
            'MIT License © 2026 Leonid Danilov. Built with [Astro Starlight](https://starlight.astro.build) and [Lucode](https://github.com/lucas-labs/lucode-starlight-theme).',
        }),
      ],
      sidebar: [
        {
          label: 'Start Here',
          items: pages('start/overview', 'start/installation', 'start/quick-start'),
        },
        {
          label: 'Guides',
          items: pages(
            'guides/scheduling',
            'guides/routing',
            'guides/review-follow-ups',
            'guides/interactive-mode',
            'guides/logs',
            'guides/stopping-a-run',
          ),
        },
        {
          label: 'Agents',
          items: pages(
            'agents',
            'agents/improver',
            'agents/security-analyst',
            'agents/coder',
            'agents/test-writer',
            'agents/reviewer',
            'agents/custom-agents',
          ),
        },
        {
          label: 'Configuration',
          items: pages(
            'configuration/project',
            'configuration/agent',
            'configuration/memory',
            'configuration/on-finish-hooks',
            'configuration/notifications',
            'configuration/identities',
          ),
        },
        {
          label: 'Concepts',
          items: pages(
            'concepts/task-lifecycle',
            'concepts/aven-tasks',
            'concepts/deduplication',
            'concepts/state',
            'concepts/locking-and-worktrees',
          ),
        },
        {
          label: 'Reference',
          items: pages(
            'reference/commands',
            'reference/commands/init',
            'reference/commands/run',
            'reference/commands/cron',
            'reference/commands/ensure-merge',
            'reference/commands/status',
            'reference/commands/projects',
            'reference/commands/tui',
            'reference/commands/clean',
            'reference/commands/skill',
            'reference/claude-code-skills',
            'reference/limitations',
          ),
        },
        { label: 'Contributing', items: pages('development') },
      ],
    }),
  ],
});

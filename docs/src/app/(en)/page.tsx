import Link from 'next/link';
import { HomeLayout } from 'fumadocs-ui/layouts/home';
import { baseOptions } from '@/lib/layout.shared';
import { buttonVariants } from 'fumadocs-ui/components/ui/button';

export const metadata = { title: 'Vivid — Actors for Go', description: 'Build concurrent and distributed applications with Go Actors.' };

export default function Home() {
  return (
    <HomeLayout {...baseOptions('en')}>
      <main className="mx-auto w-full max-w-5xl px-6 py-24 md:py-32">
        <p className="text-sm text-fd-muted-foreground">Go · Actor model · Distributed applications</p>
        <h1 className="vivid-hero-title-gradient mt-6 text-6xl font-bold">Vivid</h1>
        <p className="mt-8 max-w-3xl text-3xl font-semibold leading-tight">Build with messages. Scale across nodes.</p>
        <p className="mt-6 max-w-2xl text-lg text-fd-muted-foreground">An Actor framework for Go with local and remote messaging, supervision, virtual Actors and a consistent cluster store. Start locally, then use the same business references across your cluster.</p>
        <p className="mt-4 text-sm text-fd-muted-foreground">Under active development. Review the current guarantees and release notes before adopting it.</p>
        <div className="mt-10 flex flex-wrap gap-4">
          <Link href="/docs" className={buttonVariants({ color: 'primary' })}>Get started</Link>
          <Link href="/docs/cluster" className={buttonVariants({ color: 'outline' })}>Explore clustering</Link>
        </div>
        <pre className="mt-12 overflow-auto rounded-xl border bg-fd-card p-6"><code>go get github.com/kercylan98/vivid</code></pre>
        <div className="mt-16 grid gap-6 sm:grid-cols-2">
          {[
            ['Actors and messaging', 'Create Actors, exchange messages and manage their lifecycle.', '/docs/basics/implementing-actor'],
            ['Async business logic', 'Continue requests and tasks on the Actor mailbox with bounded concurrency.', '/docs/basics/async-business'],
            ['Clustering and state', 'Route virtual Actors and use the consistent namespaced KV store.', '/docs/cluster'],
            ['Testing and metrics', 'Test with real systems and probes, and export metrics to Prometheus.', '/docs/testing'],
          ].map(([title, description, href]) => <Link key={href} href={href} className="rounded-xl border bg-fd-card p-6 hover:bg-fd-accent">
            <h2 className="font-semibold">{title}</h2><p className="mt-2 text-sm text-fd-muted-foreground">{description}</p>
          </Link>)}
        </div>
      </main>
    </HomeLayout>
  );
}

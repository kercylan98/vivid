import { HomeLayout } from 'fumadocs-ui/layouts/home';
import { HomePage } from '@/components/home-page';
import { baseOptions } from '@/lib/layout.shared';

export const metadata = { title: 'Vivid — Actors for Go', description: 'Build concurrent and distributed applications with Go Actors.' };

export default function Page() {
  return <HomeLayout {...baseOptions('en')}><HomePage locale="en" /></HomeLayout>;
}

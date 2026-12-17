'use client';

import Link from 'next/link';
import type { Locale } from '@/lib/i18n';
import { Banner } from 'fumadocs-ui/components/banner';
import { Card } from 'fumadocs-ui/components/card';
import { buttonVariants } from 'fumadocs-ui/components/ui/button';
import {
  Zap,
  MessageSquare,
  Globe,
  Shield,
  Clock,
  Type,
  BookOpen,
  Github,
  ArrowRight,
  Layers,
  FileText,
} from 'lucide-react';
import { HomeHero } from '@/components/home-hero';
import { HomeSection, HomeSectionStagger, HomeSectionItem } from '@/components/home-section';
import { motion } from 'motion/react';

function getFeatureCards(t: (zh: string, en: string) => string): Array<{
  icon: typeof Zap;
  title: string;
  description: string;
  href: string;
}> { return [
  {
    icon: Zap,
    title: t('完整 Actor 模型', 'The Actor model'),
    description: t('ActorSystem、ActorContext、ActorRef 等核心抽象，树状层级与生命周期，类型安全的消息传递', 'Actor systems, contexts and references, with hierarchical lifecycles and typed messaging.'),
    href: '/zh/docs/introduction/what-is-vivid',
  },
  {
    icon: MessageSquare,
    title: t('灵活消息传递', 'Flexible messaging'),
    description: t('Tell（发后即忘）与 Ask（请求-响应）、Reply、Future；PipeTo、Entrust 等进阶能力', 'Tell, Ask, Reply and Future, with PipeTo and Entrust for asynchronous workflows.'),
    href: '/zh/docs/basics/message-delivery',
  },
  {
    icon: Globe,
    title: t('网络透明与 Remoting', 'Location-transparent remoting'),
    description: t('本地与远程同一套 API，ActorRef 按地址自动路由，内置跨节点通信与编解码', 'Use the same ActorRef API locally and remotely, with cross-node transport and codecs.'),
    href: '/zh/docs/config/remoting',
  },
  {
    icon: Shield,
    title: t('监督与容错', 'Supervision and recovery'),
    description: t('OneForOne / OneForAll，重启、停止、恢复与升级，退避与抖动可配置', 'OneForOne and OneForAll strategies, with restart, stop, resume and escalation policies.'),
    href: '/zh/docs/config/supervision',
  },
  {
    icon: Clock,
    title: t('调度与行为栈', 'Scheduling and behaviors'),
    description: t('Once / Loop / Cron 调度，Become / UnBecome 行为切换，适合状态机与定时任务', 'Once, Loop and Cron scheduling, plus Become and UnBecome for stateful behaviors.'),
    href: '/zh/docs/basics/scheduler',
  },
  {
    icon: Type,
    title: t('类型安全与错误体系', 'Typed results and errors'),
    description: t('消息与 Future 泛型、预定义错误码、errors.Is/As 与跨节点错误序列化', 'Generic message and Future helpers, errors.Is/As, and errors carried across nodes.'),
    href: '/zh/docs/config/errors',
  },
]; }

function getDocLinks(t: (zh: string, en: string) => string): Array<{ title: string; href: string; brief: string }> { return [
  { title: t('什么是 Vivid', 'What is Vivid?'), href: '/zh/docs/introduction/what-is-vivid', brief: t('定位、核心特性与架构概览', 'Purpose, core capabilities and architecture.') },
  { title: t('快速开始', 'Quick start'), href: '/zh/docs', brief: t('安装到第一个 Actor 的完整步骤', 'Install Vivid and run your first Actor.') },
  { title: t('Actor 引用（ActorRef）', 'Actor references'), href: '/zh/docs/basics/actor-ref', brief: t('寻址与能力句柄、位置透明', 'Addressing, reference capabilities and location transparency.') },
  { title: t('消息投递', 'Message delivery'), href: '/zh/docs/basics/message-delivery', brief: 'Tell, Ask, Reply, Future' },
]; }

function getUseCases(t: (zh: string, en: string) => string) { return [
  t('分布式系统与跨节点通信', 'Distributed systems and cross-node messaging'),
  t('高并发与异步任务', 'Concurrent and asynchronous work'),
  t('微服务与 RPC 风格请求-响应', 'Services and request-response interactions'),
  t('状态机与事件驱动', 'State machines and event-driven applications'),
  t('定时 / 周期任务', 'Scheduled and recurring tasks'),
  t('容错与优雅停机', 'Recovery and graceful shutdown'),
]; }

export function HomePage({ locale }: { locale: Locale }) {
  const t = (zh: string, en: string) => locale === 'zh' ? zh : en;
  const localized = (href: string) => locale === 'zh' ? href : href.replace('/zh/docs', '/docs');
  const featureCards = getFeatureCards(t);
  const docLinks = getDocLinks(t);
  const useCases = getUseCases(t);
  return (
    <>
      <Banner
        id="dev-status"
        variant="normal"
        height="auto"
        changeLayout={false}
        className="border-b border-fd-border/80 bg-fd-card/80 py-2.5 text-center text-sm backdrop-blur-sm"
      >
        {t('当前处于活跃开发阶段，API 可能发生变更，生产使用前请查看', 'Vivid is under active development. APIs may change; review the')} {' '}
        <a
          href="https://github.com/kercylan98/vivid/releases"
          target="_blank"
          rel="noopener noreferrer"
          className="font-medium text-[var(--vivid-gold)] underline underline-offset-2 hover:text-[var(--vivid-gold-soft)]"
        >
          {t('更新日志', 'release notes')}
        </a>
      </Banner>

      <div className="vivid-home-content">
        <HomeHero locale={locale} />

        {/* 设计理念：淡底区分，留白充足 */}
        <section className="vivid-section-alt py-20 md:py-24">
          <div className="mx-auto max-w-4xl px-6 text-center md:px-8">
            <HomeSection>
              <p className="text-fd-muted-foreground md:text-lg leading-relaxed">
                {locale === 'zh' ? <>Actor 通过 <strong className="text-fd-foreground">消息</strong> 与 <strong className="text-fd-foreground">引用（ActorRef）</strong> 与外界交互；引用将身份与位置解耦，同一套 API 即可用于本地与远程，实现位置透明。</> : <>Actors interact through <strong className="text-fd-foreground">messages</strong> and <strong className="text-fd-foreground">references</strong>. References separate identity from location, so the same API works locally and across nodes.</>}
              </p>
            </HomeSection>
          </div>
        </section>

        {/* 立即尝试：终端风格 */}
        <section className="py-20 md:py-28">
          <div className="mx-auto w-full max-w-6xl px-6 md:px-8">
            <HomeSection>
              <h2 className="vivid-section-title vivid-section-heading vivid-section-heading-accent text-center">
                {t('立即尝试', 'Try Vivid')}
              </h2>
            </HomeSection>
            <HomeSection delay={0.08}>
              <p className="mx-auto mt-6 max-w-xl text-center text-fd-muted-foreground md:mt-7 md:text-lg">
                {t('一条命令安装，按文档创建系统与 Actor，即可完成消息收发', 'Install with one command, create a system and an Actor, then exchange your first message.')}
              </p>
            </HomeSection>
            <HomeSection delay={0.12}>
              <div className="mx-auto mt-12 max-w-2xl md:mt-16">
                <div className="vivid-terminal-window">
                <div className="title-bar">
                  <span className="dot" />
                  <span className="dot" />
                  <span className="dot" />
                  <span className="ml-2">Terminal</span>
                </div>
                <div className="border-t-0 border border-fd-border bg-[var(--vivid-terminal-bg)] p-5 md:p-6">
                  <div className="flex items-start gap-3 font-mono text-sm">
                    <span className="select-none text-[var(--vivid-gold-muted)]">$</span>
                    <code className="block flex-1 text-[var(--vivid-gold-soft)]">
                      go get github.com/kercylan98/vivid
                    </code>
                  </div>
                  <div className="mt-3 flex items-start gap-3 font-mono text-xs text-fd-muted-foreground md:text-sm">
                    <span className="select-none text-[var(--vivid-gold-muted)]">&gt;</span>
                    <code className="block flex-1 text-[var(--vivid-gold-muted)]">
                      system.ActorOf(&amp;EchoActor&#123;&#125;, vivid.WithActorName(&quot;echo&quot;))
                    </code>
                  </div>
                  <p className="mt-4 text-sm leading-relaxed text-fd-muted-foreground">
                    {t('通过 bootstrap.NewActorSystem() 创建系统，用 ActorOf 创建 Actor，再以 Tell/Ask 收发消息；完整步骤见', 'Create a system with bootstrap.NewActorSystem(), create an Actor with ActorOf, then exchange messages with Tell and Ask. Follow the')} {' '}
                    <Link
                      href={localized("/zh/docs")}
                      className="font-medium text-[var(--vivid-gold-soft)] underline underline-offset-2 hover:text-[var(--vivid-gold)]"
                    >
                      {t('快速开始', 'Quick start')}
                    </Link>
                    {locale === 'zh' ? '。' : '.'}
                  </p>
                </div>
                </div>
              </div>
              <p className="mt-4 flex items-center justify-center gap-2 text-sm text-fd-muted-foreground">
                <ArrowRight className="size-4" />
                {t('概念与进阶能力请从文档左侧导航进入', 'Explore the documentation for concepts and advanced capabilities.')}
              </p>
            </HomeSection>
          </div>
        </section>

        {/* 核心特性：交替背景 */}
        <section className="vivid-section-alt py-20 md:py-28">
          <div className="mx-auto w-full max-w-6xl px-6 md:px-8">
            <HomeSection>
              <h2 className="vivid-section-title vivid-section-heading vivid-section-heading-accent text-center">
                {t('核心特性', 'Core capabilities')}
              </h2>
            </HomeSection>
            <HomeSection delay={0.06}>
              <p className="mx-auto mt-6 max-w-2xl text-center text-fd-muted-foreground md:mt-8 md:text-lg">
                {t('Actor 模型完整实现，从本地到分布式、从消息投递到监督容错一站到位', 'Build from local Actors to distributed systems, with messaging, supervision and recovery.')}
              </p>
            </HomeSection>
            <HomeSectionStagger className="mt-12 grid gap-6 sm:grid-cols-2 lg:mt-16 lg:grid-cols-3 lg:gap-8" staggerDelay={0.08}>
              {featureCards.map((item) => (
                <HomeSectionItem key={item.title}>
                  <motion.div className="h-full" whileHover={{ y: -6 }} transition={{ duration: 0.25, ease: [0.22, 1, 0.36, 1] }}>
                    <Card
                    icon={<item.icon className="size-5 text-[var(--vivid-gold)]" />}
                    title={item.title}
                    description={item.description}
                    href={localized(item.href)}
                    className="h-full border-fd-border/80 hover:border-[var(--vivid-gold-muted)]"
                  />
                  </motion.div>
                </HomeSectionItem>
              ))}
            </HomeSectionStagger>
          </div>
        </section>

        {/* 推荐阅读 */}
        <section className="py-20 md:py-28">
          <div className="mx-auto w-full max-w-6xl px-6 md:px-8">
            <HomeSection>
              <h2 className="vivid-section-title vivid-section-heading vivid-section-heading-accent text-center">
                {t('推荐阅读', 'Start exploring')}
              </h2>
            </HomeSection>
            <HomeSection delay={0.06}>
              <p className="mx-auto mt-6 max-w-xl text-center text-fd-muted-foreground md:mt-7 md:text-lg">
                {t('从概念到实践，按文档顺序快速建立完整认知', 'Follow the guides from the core concepts to a working application.')}
              </p>
            </HomeSection>
            <HomeSectionStagger className="mt-12 grid gap-5 sm:grid-cols-2 lg:mt-14 lg:gap-6" staggerDelay={0.07}>
              {docLinks.map((doc) => (
                <HomeSectionItem key={doc.href}>
                  <Link
                    href={localized(doc.href)}
                    className="vivid-doc-card vivid-card-hover flex items-start gap-4 rounded-2xl border border-fd-border/80 bg-fd-card p-6 transition-colors hover:border-[var(--vivid-gold-muted)] hover:bg-fd-muted/30 md:p-7"
                  >
                  <span className="flex h-12 w-12 shrink-0 items-center justify-center rounded-xl bg-[var(--vivid-gold)]/15 text-[var(--vivid-gold)]">
                    <FileText className="size-6" />
                  </span>
                  <div className="min-w-0 flex-1">
                    <h3 className="text-lg font-semibold text-fd-foreground">{doc.title}</h3>
                    <p className="mt-1.5 text-sm text-fd-muted-foreground">{doc.brief}</p>
                  </div>
                  <ArrowRight className="size-5 shrink-0 text-fd-muted-foreground" />
                </Link>
                </HomeSectionItem>
              ))}
            </HomeSectionStagger>
          </div>
        </section>

        {/* 适用场景 */}
        <section className="vivid-section-alt py-20 md:py-28">
          <div className="mx-auto w-full max-w-6xl px-6 md:px-8">
            <HomeSection>
              <h2 className="vivid-section-title vivid-section-heading vivid-section-heading-accent text-center">
                {t('适用场景', 'Where Vivid fits')}
              </h2>
            </HomeSection>
            <HomeSection delay={0.06}>
              <p className="mx-auto mt-6 max-w-xl text-center text-fd-muted-foreground md:mt-7 md:text-lg">
                {t('基于消息与引用的并发与分布式能力，覆盖多种架构需求', 'Combine messages and references to structure concurrent and distributed applications.')}
              </p>
            </HomeSection>
            <HomeSectionStagger className="mt-12 flex flex-wrap justify-center gap-4 lg:mt-14" staggerDelay={0.04}>
              {useCases.map((label) => (
                <HomeSectionItem key={label}>
                  <span className="inline-flex items-center rounded-full border border-fd-border/80 bg-fd-card px-5 py-2.5 text-sm font-medium text-fd-foreground shadow-sm">
                    <Layers className="mr-2 size-4 text-[var(--vivid-gold-muted)]" />
                    {label}
                  </span>
                </HomeSectionItem>
              ))}
            </HomeSectionStagger>
          </div>
        </section>
      </div>

      {/* CTA：独立于内容区，全宽、强视觉冲击 + 进入动效 */}
      <motion.section
        className="vivid-cta-section"
        initial="hidden"
        whileInView="visible"
        viewport={{ once: true, margin: '-80px' }}
        variants={{
          hidden: { opacity: 0 },
          visible: {
            opacity: 1,
            transition: { staggerChildren: 0.12, delayChildren: 0.08 },
          },
        }}
      >
        <div className="vivid-cta-section-inner">
          <motion.h2
            className="vivid-cta-title vivid-hero-title-gradient vivid-section-title vivid-section-heading-accent"
            variants={{ hidden: { opacity: 0, y: 24 }, visible: { opacity: 1, y: 0 } }}
            transition={{ duration: 0.5, ease: [0.22, 1, 0.36, 1] }}
          >
            {t('准备好构建分布式应用了吗？', 'Ready to build across nodes?')}
          </motion.h2>
          <motion.p
            className="mt-5 text-lg text-fd-muted-foreground md:mt-6 md:text-xl"
            variants={{ hidden: { opacity: 0, y: 20 }, visible: { opacity: 1, y: 0 } }}
            transition={{ duration: 0.45, ease: [0.22, 1, 0.36, 1] }}
          >
            {t('从文档与快速开始章节开始，或到 GitHub 查看源码与参与贡献', 'Start with the guides, or explore the source and contribute on GitHub.')}
          </motion.p>
          <motion.div
            className="mt-10 flex flex-wrap justify-center gap-4 md:mt-12 md:gap-5"
            variants={{ hidden: { opacity: 0, y: 16 }, visible: { opacity: 1, y: 0 } }}
            transition={{ duration: 0.5, ease: [0.22, 1, 0.36, 1] }}
          >
            <Link
              href={localized("/zh/docs")}
              className={`${buttonVariants({ color: 'primary', size: 'sm' })} vivid-btn-glow gap-2 px-8 py-4 text-base shadow-[0_0_24px_rgba(212,175,55,0.3)] md:px-10`}
            >
              <BookOpen className="size-5" />
              {t('阅读文档', 'Read the docs')}
            </Link>
            <a
              href="https://github.com/kercylan98/vivid"
              target="_blank"
              rel="noopener noreferrer"
              className={`${buttonVariants({ color: 'outline', size: 'sm' })} vivid-btn-outline-hover gap-2 border-[var(--vivid-gold-muted)] px-8 py-4 text-base text-fd-foreground hover:border-[var(--vivid-gold)] hover:bg-[var(--vivid-gold-subtle)] md:px-10`}
            >
              <Github className="size-5" />
              {t('查看 GitHub', 'View on GitHub')}
            </a>
          </motion.div>
        </div>
      </motion.section>
    </>
  );
}

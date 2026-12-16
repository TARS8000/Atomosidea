import AuroraAppView from '../components/AuroraAppView';

/** ほかの鯖の静的サイトのページ（/aurora/:node/sites/:id。Docs/AuroraLink.md 4.13.10）。中身は AuroraAppView。 */
const AuroraSitePage = () => <AuroraAppView kind="site" />;

export default AuroraSitePage;

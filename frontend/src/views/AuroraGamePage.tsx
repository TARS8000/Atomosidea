import AuroraAppView from '../components/AuroraAppView';

/** ほかの鯖のゲームのページ（/aurora/:node/games/:id。Docs/AuroraLink.md 4.13.10）。中身は AuroraAppView。 */
const AuroraGamePage = () => <AuroraAppView kind="game" />;

export default AuroraGamePage;

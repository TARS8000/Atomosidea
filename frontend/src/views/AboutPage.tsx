import { Container, Box } from '@mui/material';
import FeatureIntro from '../components/FeatureIntro';

/**
 * Atmosidea でできることの紹介ページ（/about）。ログインしていてもしていなくても見られる。
 * 同じ紹介は、ログインしていない人にはトップ（/）の一覧の上にも出る（HomePage）。
 */
const AboutPage = () => (
  <Container maxWidth="lg">
    <Box sx={{ my: 4 }}>
      <FeatureIntro variant="page" />
    </Box>
  </Container>
);

export default AboutPage;

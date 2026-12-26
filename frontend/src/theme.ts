import { createTheme } from '@mui/material/styles';

// アプリ全体で使う MUI テーマを作成する（App.tsx の ThemeProvider に渡す）。
const baseTheme = createTheme({
  palette: {
    primary: {
      main: '#556cd6',
    },
    secondary: {
      main: '#19857b',
    },
    error: {
      // MUI の既定の赤（main は red[700]・light は red[400]・dark は red[800]）。warning・info・success は MUI の既定のまま。
      // 前は main: '#red'（色として無効）で、サイト中の赤い知らせ（severity="error"）に色が付かなかった
      main: '#d32f2f',
      light: '#ef5350',
      dark: '#c62828',
      contrastText: '#fff',
    },
    background: {
      default: '#f4f6f8',
      paper: '#ffffff',
    },
  },
  typography: {
    // OS 標準のシステムフォントを優先し、最後に絵文字用フォントを指定する。
    fontFamily: [
      '-apple-system',
      'BlinkMacSystemFont',
      '"Segoe UI"',
      'Roboto',
      '"Helvetica Neue"',
      'Arial',
      'sans-serif',
      '"Apple Color Emoji"',
      '"Segoe UI Emoji"',
      '"Segoe UI Symbol"',
    ].join(','),
    h4: {
      fontWeight: 700,
      fontSize: '2.2rem',
    },
  },
  // MUI コンポーネントの既定スタイルを上書きする。
  components: {
    MuiPaper: {
      styleOverrides: {
        root: {
          borderRadius: 8,
        },
      },
    },
    // カードにホバー時の拡大と影のアニメーションを付ける（HomePage・MyPage では sx の指定で上書きされる）。
    MuiCard: {
      styleOverrides: {
        root: {
          transition: 'transform 0.2s ease-in-out, box-shadow 0.2s ease-in-out',
          '&:hover': {
            transform: 'scale(1.03)',
            boxShadow: '0 8px 20px -12px rgba(0,0,0,0.3)',
          },
        },
      },
    },
  },
});

// スマホ幅（600px 未満）でだけ見出しの文字を小さくする（sm 以上は今までと同じ大きさのまま）。
// MUI の responsiveFontSizes は PC 幅でも大きさを丸め直して見た目が変わるので使わない。
const phone = baseTheme.breakpoints.down('sm');
const theme = createTheme(baseTheme, {
  typography: {
    h4: { [phone]: { fontSize: '1.6rem' } },
    h5: { [phone]: { fontSize: '1.3rem' } },
    h6: { [phone]: { fontSize: '1.1rem' } },
  },
});

export default theme;

// qrcode（npm）のうち、このアプリで使う関数だけの型。
// @types/qrcode は @types/node を連れてきて setTimeout の型が変わり、既存のコードの型チェックが通らなくなるので使わない。
declare module 'qrcode' {
  interface QRCodeToDataURLOptions {
    margin?: number;
    width?: number;
    errorCorrectionLevel?: 'L' | 'M' | 'Q' | 'H';
  }
  function toDataURL(text: string, options?: QRCodeToDataURLOptions): Promise<string>;
  const QRCode: { toDataURL: typeof toDataURL };
  export { toDataURL };
  export default QRCode;
}

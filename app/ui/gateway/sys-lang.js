<script>
(function(){
var KEY=__KEY__;
var MARK=__MARK__;
var LOCALES=__LOCALES__;
function mapLang(r){
  if(!r)return "";
  var s=String(r).replace(/_/g,"-").replace(/^\s+|\s+$/g,"");
  if(!s)return "";
  var low=s.toLowerCase(),i;
  for(i=0;i<LOCALES.length;i++){if(LOCALES[i].toLowerCase()===low)return LOCALES[i];}
  if(low.indexOf("zh")===0){
    if(low.indexOf("hant")>-1||low.indexOf("tw")>-1||low.indexOf("hk")>-1||low.indexOf("mo")>-1)return "zh-Hant";
    return "zh-Hans";
  }
  if(low.indexOf("pt")===0)return "pt-BR";
  if(low.indexOf("ro")===0)return "ro-RO";
  var p=low.split("-")[0];
  for(i=0;i<LOCALES.length;i++){if(LOCALES[i].toLowerCase()===p)return p;}
  return "";
}
function readStored(){
  try{
    var r=localStorage.getItem(KEY);
    if(r===null)return {};
    var o=JSON.parse(r);
    return (o&&typeof o==="object")?o:null;
  }catch(e){return null;}
}
function readMark(){try{return localStorage.getItem(MARK)||"";}catch(e){return "";}}
/* 返回 true 表示改动了持久化设置，需 reload 才能生效 */
window.__qbApplySysLang=function(raw,isBootstrap){
  var L=mapLang(raw);
  if(!L)return false;
  window.__QB_SYS_LANG=L;
  try{document.documentElement.setAttribute("lang",L);}catch(e){}
  try{
    var mark=readMark();
    /* 首屏引导只做一次：已有标记说明本浏览器已处理过，绝不回写覆盖 SDK 校正结果 */
    if(isBootstrap&&mark)return false;
    var obj=readStored();
    if(obj===null)return false;
    var cur=obj.language||"";
    if(mark){
      if(cur!==mark)return false;      /* 用户已手选其它语言：永久让位 */
      if(cur===L)return false;
    }else{
      if(cur===L)return false;
      if(cur&&cur!=="en")return false; /* 用户手选过：尊重 */
      if(!cur&&L==="en")return false;  /* 默认即英文，无需写入 */
    }
    obj.language=L;
    localStorage.setItem(KEY,JSON.stringify(obj));
    localStorage.setItem(MARK,L);
    return true;
  }catch(e){return false;}
};
try{window.__qbApplySysLang(__RAW__,true);}catch(e){}
})();
</script>